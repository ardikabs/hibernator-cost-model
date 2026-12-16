/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package aws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	fixtureDir = "testdata/"

	// Versions inside the fixtures.
	fixtureEC2Version = "20261214215958"
	fixtureRDSVersion = "20261214210433"

	spotPath           = "/spot-advisor-data.json"
	regionIndexPath    = "/offers/v1.0/aws/AmazonEC2/current/region_index.json"
	rdsRegionIndexPath = "/offers/v1.0/aws/AmazonRDS/current/region_index.json"
	spotLastModified   = "Fri, 20 Mar 2026 23:38:55 GMT"

	// testRetryMax is the request-level retry budget of the test client, the
	// same as production's, so request counts keep their meaning.
	testRetryMax = DefaultRetryMax
)

func newTestClient(overrides HTTPClientConfig) *http.Client {
	cfg := HTTPClientConfig{
		RetryMax:     testRetryMax,
		RetryWaitMin: time.Millisecond,
		RetryWaitMax: 5 * time.Millisecond,
	}
	if overrides.RetryMax != 0 {
		cfg.RetryMax = overrides.RetryMax
	}
	if overrides.RetryWaitMin != 0 {
		cfg.RetryWaitMin = overrides.RetryWaitMin
	}
	if overrides.RetryWaitMax != 0 {
		cfg.RetryWaitMax = overrides.RetryWaitMax
	}
	if overrides.WrapTransport != nil {
		cfg.WrapTransport = overrides.WrapTransport
	}
	return NewHTTPClientWithConfig(cfg)
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(fixtureDir + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// fakeAWS stands in for the pricing host and the Spot Advisor bucket. It only
// ever serves the small fixtures, so no test can pull a real price file.
type fakeAWS struct {
	*httptest.Server

	mu       sync.Mutex
	hits     map[string]int
	total    int
	handlers map[string]http.HandlerFunc

	ec2, rds, spot, regionIndex, rdsRegionIndex []byte
	spotModified                                string
}

func newFakeAWS(t *testing.T) *fakeAWS {
	t.Helper()
	f := &fakeAWS{
		hits:         map[string]int{},
		handlers:     map[string]http.HandlerFunc{},
		ec2:          readFixture(t, "ec2-excerpt.json"),
		rds:          readFixture(t, "rds-excerpt.json"),
		spot:         readFixture(t, "spot-excerpt.json"),
		regionIndex:  []byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/us-east-1/index.json"},"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/eu-west-1/index.json"},"ap-southeast-3":{"regionCode":"ap-southeast-3","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261215010101/ap-southeast-3/index.json"},"cn-north-1":{},"invalid/region":{}}}`),
		rdsRegionIndex: []byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/us-east-1/index.json"},"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/eu-west-1/index.json"},"ap-southeast-3":{"regionCode":"ap-southeast-3","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261215020202/ap-southeast-3/index.json"}}}`),
		spotModified: spotLastModified,
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAWS) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.Method+" "+r.URL.Path]++
	f.total++
	h := f.handlers[r.URL.Path]
	f.mu.Unlock()

	if h != nil {
		h(w, r)
		return
	}

	switch {
	case r.URL.Path == regionIndexPath:
		w.Write(f.regionIndex)
	case r.URL.Path == rdsRegionIndexPath:
		w.Write(f.rdsRegionIndex)
	case strings.HasPrefix(r.URL.Path, "/offers/v1.0/aws/AmazonEC2/current/") && strings.HasSuffix(r.URL.Path, "/index.json"):
		w.Write(f.ec2)
	case strings.HasPrefix(r.URL.Path, "/offers/v1.0/aws/AmazonRDS/current/") && strings.HasSuffix(r.URL.Path, "/index.json"):
		w.Write(f.rds)
	case r.URL.Path == spotPath:
		w.Header().Set("Last-Modified", f.spotModified)
		w.Write(f.spot)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAWS) handle(path string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[path] = h
}

func (f *fakeAWS) hitCount(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[method+" "+path]
}

func (f *fakeAWS) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total
}

func (f *fakeAWS) fetcher() *Fetcher {
	return f.fetcherWith(HTTPClientConfig{})
}

func (f *fakeAWS) fetcherWith(overrides HTTPClientConfig) *Fetcher {
	fe := NewFetcher(newTestClient(overrides))
	fe.BaseURL = f.URL
	fe.SpotURL = f.URL + spotPath
	fe.BodyRetryDelay = 0
	return fe
}

func TestFetchRegions_FiltersAndSorts(t *testing.T) {
	srv := newFakeAWS(t)

	regions, err := srv.fetcher().FetchRegions(context.Background())
	if err != nil {
		t.Fatalf("FetchRegions: %v", err)
	}
	want := []string{"ap-southeast-3", "eu-west-1", "us-east-1"}
	if !reflect.DeepEqual(regions, want) {
		t.Errorf("regions = %v, want %v", regions, want)
	}
}

func TestFetchRegions_EmptyOrInvalidErrors(t *testing.T) {
	for name, body := range map[string]string{
		"empty regions":     `{"regions":{}}`,
		"only china":        `{"regions":{"cn-north-1":{},"cn-northwest-1":{}}}`,
		"only invalid keys": `{"regions":{"global":{},"../bad":{}}}`,
		"malformed json":    `{`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := newFakeAWS(t)
			srv.handle(regionIndexPath, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			})
			if _, err := srv.fetcher().FetchRegions(context.Background()); err == nil {
				t.Fatalf("%s: expected error", name)
			}
		})
	}
}

func TestFetchRegion_ReturnsParsedRatesAndSources(t *testing.T) {
	srv := newFakeAWS(t)

	got, err := srv.fetcher().FetchRegion(context.Background(), "eu-west-1", DefaultRDSEngines())
	if err != nil {
		t.Fatalf("FetchRegion: %v", err)
	}

	if got.Region != "eu-west-1" {
		t.Errorf("Region = %q", got.Region)
	}
	if rate := got.EC2["os=linux"]["m5.large"]; rate != 0.096 {
		t.Errorf("ec2 linux m5.large = %v, want 0.096", rate)
	}
	if len(got.RDS) == 0 {
		t.Error("RDS rates are empty")
	}

	if len(got.Sources) != 2 {
		t.Fatalf("sources = %+v, want EC2 and RDS entries", got.Sources)
	}
	byOffer := map[string]string{}
	versions := map[string]string{}
	for _, e := range got.Sources {
		byOffer[e.Offer] = e.URL
		versions[e.Offer] = e.Version
	}
	for offer, want := range map[string]string{
		"AmazonEC2": srv.URL + "/offers/v1.0/aws/AmazonEC2/current/eu-west-1/index.json",
		"AmazonRDS": srv.URL + "/offers/v1.0/aws/AmazonRDS/current/eu-west-1/index.json",
	} {
		if byOffer[offer] != want {
			t.Errorf("%s url = %q, want %q", offer, byOffer[offer], want)
		}
	}
	if versions["AmazonEC2"] != fixtureEC2Version || versions["AmazonRDS"] != fixtureRDSVersion {
		t.Errorf("versions = %v", versions)
	}
}

func TestFetchRegion_RejectsInvalidRegion(t *testing.T) {
	for _, region := range []string{"", "../x", "us-east-1/..", "US-EAST-1", strings.Repeat("a", 40)} {
		t.Run(fmt.Sprintf("%q", region), func(t *testing.T) {
			srv := newFakeAWS(t)
			f := srv.fetcher()

			if _, err := f.FetchRegion(context.Background(), region, DefaultRDSEngines()); err == nil {
				t.Error("FetchRegion accepted an invalid region")
			}
			if n := srv.requests(); n != 0 {
				t.Errorf("%d requests reached the server for an invalid region", n)
			}
		})
	}
}

func TestFetch_RetriesOn5xxNotOn404(t *testing.T) {
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"

	t.Run("5xx is retried", func(t *testing.T) {
		srv := newFakeAWS(t)
		var mu sync.Mutex
		calls := 0
		srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n <= 2 {
				http.Error(w, "boom", http.StatusServiceUnavailable)
				return
			}
			w.Write(srv.ec2)
		})

		if _, err := srv.fetcher().FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines()); err != nil {
			t.Fatalf("FetchRegion: %v", err)
		}
		if got := srv.hitCount("GET", path); got != 3 {
			t.Errorf("attempts = %d, want 3", got)
		}
	})

	t.Run("persistent 5xx gives up", func(t *testing.T) {
		srv := newFakeAWS(t)
		srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		})
		_, err := srv.fetcher().FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines())
		if err == nil {
			t.Fatal("expected an error")
		}
		url := srv.URL + path
		if got := srv.hitCount("GET", path); got != 1+testRetryMax {
			t.Errorf("attempts = %d, want %d", got, 1+testRetryMax)
		}
		if !strings.Contains(err.Error(), url) {
			t.Errorf("error %q does not name the URL %s", err, url)
		}
		if !strings.Contains(err.Error(), "502") {
			t.Errorf("error %q does not carry the final status", err)
		}
	})

	t.Run("persistent 429 gives up", func(t *testing.T) {
		srv := newFakeAWS(t)
		srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "slow down", http.StatusTooManyRequests)
		})
		_, err := srv.fetcher().FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines())
		if err == nil {
			t.Fatal("expected an error")
		}
		if got := srv.hitCount("GET", path); got != 1+testRetryMax {
			t.Errorf("attempts = %d, want %d", got, 1+testRetryMax)
		}
		if !strings.Contains(err.Error(), srv.URL+path) || !strings.Contains(err.Error(), "giving up after") {
			t.Errorf("error %q does not name the URL and the give-up", err)
		}
	})

	t.Run("404 is not retried", func(t *testing.T) {
		srv := newFakeAWS(t)
		srv.handle(path, http.NotFound)
		_, err := srv.fetcher().FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines())
		if err == nil {
			t.Fatal("expected an error")
		}
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound {
			t.Errorf("expected HTTPStatusError 404, got %v", err)
		}
		if got := srv.hitCount("GET", path); got != 1 {
			t.Errorf("attempts = %d, want 1", got)
		}
	})
}

func TestFetch_TruncatedBodyErrors(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonRDS/current/eu-west-1/index.json"
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(srv.rds)))
		w.Write(srv.rds[:len(srv.rds)/2])
	})

	if _, err := srv.fetcher().FetchRegion(context.Background(), "eu-west-1", DefaultRDSEngines()); err == nil {
		t.Fatal("expected an error for a truncated body")
	}
	if got := srv.hitCount("GET", path); got != 1+DefaultMaxBodyRetries {
		t.Errorf("attempts = %d, want %d", got, 1+DefaultMaxBodyRetries)
	}
}

func TestFetch_StopsRetryingWhenContextCancelled(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	})
	f := srv.fetcherWith(HTTPClientConfig{RetryWaitMin: time.Hour, RetryWaitMax: time.Hour})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := f.FetchRegion(ctx, "us-east-1", DefaultRDSEngines()); err == nil {
		t.Fatal("expected an error")
	}
	if time.Since(start) > 10*time.Second {
		t.Error("backoff did not honor context cancellation")
	}
}

func TestFetchSpot_ReturnsAdvisorAndSource(t *testing.T) {
	srv := newFakeAWS(t)

	spot, entry, err := srv.fetcher().FetchSpot(context.Background())
	if err != nil {
		t.Fatalf("FetchSpot: %v", err)
	}
	if len(spot) == 0 {
		t.Error("spot advisor is empty")
	}
	if entry.Offer != "SpotAdvisor" || entry.URL != srv.URL+spotPath || entry.PublishedAt != "2026-03-20" {
		t.Errorf("entry = %+v", entry)
	}
}

func TestFetchSpot_MissingLastModifiedErrors(t *testing.T) {
	srv := newFakeAWS(t)
	srv.handle(spotPath, func(w http.ResponseWriter, r *http.Request) { w.Write(srv.spot) })

	if _, _, err := srv.fetcher().FetchSpot(context.Background()); err == nil {
		t.Fatal("expected an error when the spot response has no Last-Modified")
	}
}

func TestDefaultRDSEngines_ExcludesOracleEE(t *testing.T) {
	engines := DefaultRDSEngines()

	got := map[string]bool{}
	for _, e := range engines {
		got[e.APIEngine] = true
		if strings.HasPrefix(e.APIEngine, "custom-") {
			t.Errorf("custom engine %q is mapped", e.APIEngine)
		}
	}
	if got["oracle-ee"] {
		t.Error("oracle-ee must stay unmapped: its price rows are not distinguishable")
	}
	for _, want := range []string{"mysql", "postgres", "mariadb", "aurora-mysql", "aurora-postgresql",
		"sqlserver-ex", "sqlserver-web", "sqlserver-se", "sqlserver-ee", "oracle-se2"} {
		if !got[want] {
			t.Errorf("engine %q is not mapped", want)
		}
	}
	if len(engines) != 10 {
		t.Errorf("len = %d, want 10", len(engines))
	}

	// Each call must hand out its own slice so a caller cannot edit the default.
	engines[0].APIEngine = "changed"
	if DefaultRDSEngines()[0].APIEngine == "changed" {
		t.Error("DefaultRDSEngines shares state between calls")
	}
}

func TestNewFetcher_Defaults(t *testing.T) {
	client := NewHTTPClient()
	f := NewFetcher(client)
	if f.BaseURL != "https://pricing.us-east-1.amazonaws.com" ||
		f.SpotURL != "https://spot-bid-advisor.s3.amazonaws.com/spot-advisor-data.json" {
		t.Errorf("urls = %q, %q", f.BaseURL, f.SpotURL)
	}
	if f.MaxBodyRetries != 2 || f.BodyRetryDelay != time.Second {
		t.Errorf("body retries = %d every %v", f.MaxBodyRetries, f.BodyRetryDelay)
	}
	if f.RequestTimeout != 30*time.Minute {
		t.Errorf("request timeout = %v", f.RequestTimeout)
	}
	if f.Client != client {
		t.Error("the injected client was not used as given")
	}
}

func TestNewFetcher_PanicsOnNilClient(t *testing.T) {
	defer func() {
		got := recover()
		msg, _ := got.(string)
		if !strings.Contains(msg, "client") {
			t.Fatalf("recovered %v, want a panic that names the missing client", got)
		}
	}()
	NewFetcher(nil)
}

func TestFetch_NegativeMaxBodyRetriesClamped(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(srv.ec2)))
		w.Write(srv.ec2[:len(srv.ec2)/2])
	})
	f := srv.fetcher()
	f.MaxBodyRetries = -3

	_, err := f.FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines())
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "%!") || strings.Contains(err.Error(), "<nil>") {
		t.Errorf("error is malformed: %v", err)
	}
	if !strings.Contains(err.Error(), "unexpected EOF") {
		t.Errorf("error %q does not carry the underlying transfer failure", err)
	}
	if got := srv.hitCount("GET", path); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

func TestFetcher_BodyRetryDoesNotMultiplyOn404(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	srv.handle(path, http.NotFound)
	f := srv.fetcher()
	f.MaxBodyRetries = 5

	_, err := f.FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines())
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want a 404 error", err)
	}
	if got := srv.hitCount("GET", path); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

func TestFetcher_RequestAndBodyRetriesCompose(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	var mu sync.Mutex
	calls := 0
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n%2 == 1 {
			http.Error(w, "boom", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(srv.ec2)))
		w.Write(srv.ec2[:len(srv.ec2)/2])
	})

	if _, err := srv.fetcher().FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines()); err == nil {
		t.Fatal("expected an error")
	}
	want := 2 * (1 + DefaultMaxBodyRetries)
	if got := srv.hitCount("GET", path); got != want {
		t.Errorf("requests = %d, want %d (a 503 and a truncated body per body attempt)", got, want)
	}
}

func TestFetcher_BodyRetryDelayHonoursContext(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(srv.ec2)))
		w.Write(srv.ec2[:len(srv.ec2)/2])
	})
	f := srv.fetcher()
	f.BodyRetryDelay = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := f.FetchRegion(ctx, "us-east-1", DefaultRDSEngines())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context deadline", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Error("body retry wait did not honor context cancellation")
	}
}

func TestFetcher_RequestTimeoutBoundsSlowBody(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(srv.ec2)))
		w.Write(srv.ec2[:16])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	f := srv.fetcher()
	f.RequestTimeout = 50 * time.Millisecond

	start := time.Now()
	_, err := f.FetchRegion(context.Background(), "us-east-1", DefaultRDSEngines())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context deadline", err)
	}
	if got := srv.hitCount("GET", path); got != 1+DefaultMaxBodyRetries {
		t.Errorf("requests = %d, want %d", got, 1+DefaultMaxBodyRetries)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the stalled body was not cut off by the request timeout")
	}
}

func TestFetcher_RequestTimeoutAllowsSlowButHealthyBody(t *testing.T) {
	srv := newFakeAWS(t)
	srv.handle(spotPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", spotLastModified)
		half := len(srv.spot) / 2
		w.Write(srv.spot[:half])
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		w.Write(srv.spot[half:])
	})
	f := srv.fetcher()
	f.RequestTimeout = 5 * time.Second

	if _, _, err := f.FetchSpot(context.Background()); err != nil {
		t.Fatalf("FetchSpot: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

type cancelAfterReadBody struct {
	io.ReadCloser
	remaining int
	cancel    context.CancelFunc
	once      sync.Once
}

func (b *cancelAfterReadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.remaining -= n
	if b.remaining <= 0 {
		b.once.Do(b.cancel)
	}
	return n, err
}

func TestFetcher_CancelParentContextMidBodyDoesNotRetry(t *testing.T) {
	srv := newFakeAWS(t)
	path := "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"
	const prefixLen = 16
	srv.handle(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(srv.ec2)))
		w.Write(srv.ec2[:prefixLen])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu         sync.Mutex
		roundTrips int
	)
	f := srv.fetcherWith(HTTPClientConfig{
		WrapTransport: func(next http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				roundTrips++
				mu.Unlock()
				resp, err := next.RoundTrip(req)
				if err != nil {
					return nil, err
				}
				resp.Body = &cancelAfterReadBody{
					ReadCloser: resp.Body,
					remaining:  prefixLen,
					cancel:     cancel,
				}
				return resp, nil
			})
		},
	})
	f.BodyRetryDelay = 0

	_, err := f.FetchRegion(ctx, "us-east-1", DefaultRDSEngines())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), "giving up") {
		t.Errorf("err = %v, should stop immediately rather than exhausting body retries", err)
	}
	if got := srv.hitCount("GET", path); got != 1 {
		t.Errorf("server requests = %d, want 1", got)
	}
	mu.Lock()
	gotRT := roundTrips
	mu.Unlock()
	if gotRT != 1 {
		t.Errorf("client round-trips = %d, want 1", gotRT)
	}
}

func TestFetchLatest_ExtractsAnchorRegionAndSpotHead(t *testing.T) {
	srv := newFakeAWS(t)

	gotDefault, err := srv.fetcher().FetchLatest(context.Background(), DefaultAnchorRegion)
	if err != nil {
		t.Fatalf("FetchLatest(us-east-1): %v", err)
	}
	wantDefault := LatestVersions{
		AnchorRegion: DefaultAnchorRegion,
		AmazonEC2:    fixtureEC2Version,
		AmazonRDS:    fixtureRDSVersion,
		SpotAdvisor:  "2026-03-20",
	}
	if gotDefault != wantDefault {
		t.Errorf("us-east-1 versions = %+v, want %+v", gotDefault, wantDefault)
	}

	// Verify it used lightweight region_index GETs and a HEAD for SpotAdvisor,
	// without downloading any regional index.json body.
	if got := srv.hitCount(http.MethodHead, spotPath); got != 1 {
		t.Errorf("HEAD %s count = %d, want 1", spotPath, got)
	}
	if got := srv.hitCount(http.MethodGet, spotPath); got != 0 {
		t.Errorf("GET %s count = %d, want 0", spotPath, got)
	}
	if got := srv.hitCount(http.MethodGet, "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"); got != 0 {
		t.Errorf("full EC2 index.json should not be downloaded during FetchLatest, got %d hits", got)
	}

	// Custom anchor region (e.g. ap-southeast-3) reads its own versioned URLs.
	gotCustom, err := srv.fetcher().FetchLatest(context.Background(), "ap-southeast-3")
	if err != nil {
		t.Fatalf("FetchLatest(ap-southeast-3): %v", err)
	}
	wantCustom := LatestVersions{
		AnchorRegion: "ap-southeast-3",
		AmazonEC2:    "20261215010101",
		AmazonRDS:    "20261215020202",
		SpotAdvisor:  "2026-03-20",
	}
	if gotCustom != wantCustom {
		t.Errorf("ap-southeast-3 versions = %+v, want %+v", gotCustom, wantCustom)
	}
}

func TestFetchLatest_ErrorCases(t *testing.T) {
	t.Run("invalid anchor region", func(t *testing.T) {
		srv := newFakeAWS(t)
		if _, err := srv.fetcher().FetchLatest(context.Background(), "../bad"); err == nil {
			t.Fatal("expected error for invalid anchor region")
		}
		if srv.requests() != 0 {
			t.Errorf("requests = %d, want 0", srv.requests())
		}
	})

	t.Run("missing anchor region in index", func(t *testing.T) {
		srv := newFakeAWS(t)
		if _, err := srv.fetcher().FetchLatest(context.Background(), "sa-east-1"); err == nil || !strings.Contains(err.Error(), "sa-east-1") {
			t.Fatalf("err = %v, want missing anchor region error", err)
		}
	})

	t.Run("unpinned currentVersionUrl rejected", func(t *testing.T) {
		srv := newFakeAWS(t)
		srv.handle(regionIndexPath, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json"}}}`))
		})
		if _, err := srv.fetcher().FetchLatest(context.Background(), "us-east-1"); err == nil || !strings.Contains(err.Error(), "pinned version") {
			t.Fatalf("err = %v, want pinned version error", err)
		}
	})

	t.Run("spot HEAD missing Last-Modified", func(t *testing.T) {
		srv := newFakeAWS(t)
		srv.handle(spotPath, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		if _, err := srv.fetcher().FetchLatest(context.Background(), "us-east-1"); err == nil || !strings.Contains(err.Error(), "Last-Modified") {
			t.Fatalf("err = %v, want Last-Modified error", err)
		}
	})
}
