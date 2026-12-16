/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

// Package aws downloads and parses official AWS pricing data (the Price List
// bulk files, regional offer index, and Spot Advisor data), retrying transient
// failures and validating each response before building v1 rate cards.
package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	retryablehttp "github.com/hashicorp/go-retryablehttp"

	v1 "github.com/ardikabs/hibernator/api/costmodel/v1"
)

const (
	DefaultBaseURL = "https://pricing.us-east-1.amazonaws.com"
	DefaultSpotURL = "https://spot-bid-advisor.s3.amazonaws.com/spot-advisor-data.json"

	// The us-east-1 EC2 file alone is ~485 MB, so a per-request cap that suits a
	// normal API call would abort a healthy download on a slow link. The cap is a
	// context deadline over each request and its body, because the injected
	// client runs without a per-attempt timeout.
	DefaultRequestTimeout = 30 * time.Minute

	// DefaultMaxBodyRetries is how often a download is re-issued after its body
	// failed mid-stream, which retryablehttp cannot do for us.
	DefaultMaxBodyRetries = 2

	// DefaultBodyRetryDelay is the base wait; body attempt n waits n times this.
	DefaultBodyRetryDelay = time.Second

	// DefaultRetryMax is the request-level retry budget for transient HTTP errors.
	DefaultRetryMax = 3

	OfferEC2  = "AmazonEC2"
	OfferRDS  = "AmazonRDS"
	OfferSpot = "SpotAdvisor"
)

// HTTPStatusError reports a non-200 HTTP response that was not retried away.
type HTTPStatusError struct {
	Method     string
	URL        string
	StatusCode int
	Status     string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.Method, e.URL, e.Status)
}

// HTTPClientConfig configures the retryable HTTP client used for AWS downloads.
type HTTPClientConfig struct {
	RetryMax      int
	RetryWaitMin  time.Duration
	RetryWaitMax  time.Duration
	WrapTransport func(http.RoundTripper) http.RoundTripper
}

// NewHTTPClient returns the production HTTP client for Fetcher: no per-attempt
// client timeout (body downloads are bounded by Fetcher.RequestTimeout),
// RetryMax=3, ErrorPropagatedRetryPolicy, and a cloned http.DefaultTransport.
func NewHTTPClient() *http.Client {
	return NewHTTPClientWithConfig(HTTPClientConfig{
		RetryMax: DefaultRetryMax,
	})
}

// NewHTTPClientWithConfig builds a retryable *http.Client with custom retry
// settings or transport wrapping (primarily for tests).
func NewHTTPClientWithConfig(cfg HTTPClientConfig) *http.Client {
	rc := retryablehttp.NewClient()
	rc.Logger = nil
	rc.RetryMax = cfg.RetryMax
	if cfg.RetryWaitMin > 0 {
		rc.RetryWaitMin = cfg.RetryWaitMin
	}
	if cfg.RetryWaitMax > 0 {
		rc.RetryWaitMax = cfg.RetryWaitMax
	}
	rc.CheckRetry = retryablehttp.ErrorPropagatedRetryPolicy

	var transport http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = http.DefaultTransport
	}
	if cfg.WrapTransport != nil {
		transport = cfg.WrapTransport(transport)
	}

	rc.HTTPClient = &http.Client{
		Timeout:   0, // NoTimeout: per-attempt deadlines are enforced by Fetcher.attempt via context.
		Transport: transport,
	}
	return rc.StandardClient()
}

// RegionData is everything one region contributes to the catalog.
type RegionData struct {
	Region  string
	EC2     VariantRates
	RDS     VariantRates
	Sources []v1.SourceEntry
}

// RateFetcher downloads raw AWS pricing data.
type RateFetcher interface {
	FetchRegions(ctx context.Context) ([]string, error)
	FetchRegion(ctx context.Context, region string, engines []EngineMapping) (RegionData, error)
	FetchSpot(ctx context.Context) (SpotAdvisor, v1.SourceEntry, error)
	FetchLatest(ctx context.Context, anchorRegion string) (LatestVersions, error)
}

var _ RateFetcher = (*Fetcher)(nil)

// Fetcher downloads from AWS. The zero value is not usable; start from
// NewFetcher and override fields (tests point BaseURL and SpotURL at httptest).
//
// Request-level retries (connection errors, 5xx, 429; never 404) belong to the
// injected client. The Fetcher only repeats a download whose body failed
// mid-stream, which retryablehttp cannot see because it stops watching once
// the headers arrived.
type Fetcher struct {
	BaseURL string
	SpotURL string
	Client  *http.Client

	// RequestTimeout bounds each body attempt, request and body read together.
	RequestTimeout time.Duration

	MaxBodyRetries int
	BodyRetryDelay time.Duration
}

// NewFetcher returns a Fetcher with production endpoints and timeouts.
func NewFetcher(client *http.Client) *Fetcher {
	if client == nil {
		panic("aws: NewFetcher requires an HTTP client")
	}
	return &Fetcher{
		BaseURL:        DefaultBaseURL,
		SpotURL:        DefaultSpotURL,
		Client:         client,
		RequestTimeout: DefaultRequestTimeout,
		MaxBodyRetries: DefaultMaxBodyRetries,
		BodyRetryDelay: DefaultBodyRetryDelay,
	}
}

func (f *Fetcher) offerURL(offer, tail string) string {
	return strings.TrimRight(f.BaseURL, "/") + "/offers/v1.0/aws/" + offer + "/current/" + tail
}

func (f *Fetcher) regionIndexURL(offer string) string {
	return f.offerURL(offer, "region_index.json")
}

func (f *Fetcher) priceListURL(offer, region string) string {
	return f.offerURL(offer, region+"/index.json")
}

type regionIndexEntry struct {
	RegionCode        string `json:"regionCode"`
	CurrentVersionURL string `json:"currentVersionUrl"`
}

type regionIndexDocument struct {
	Regions map[string]regionIndexEntry `json:"regions"`
}

// FetchRegions fetches AWS's EC2 regional index and returns a sorted list of
// valid USD-priced AWS regions (excluding China cn-* regions).
func (f *Fetcher) FetchRegions(ctx context.Context) ([]string, error) {
	url := f.regionIndexURL(OfferEC2)
	var regions []string
	err := f.fetch(ctx, http.MethodGet, url, func(_ http.Header, body io.Reader) error {
		var doc regionIndexDocument
		if err := json.NewDecoder(body).Decode(&doc); err != nil {
			return fmt.Errorf("decode region_index: %w", wrapEOF(err))
		}
		regions = regions[:0]
		for r := range doc.Regions {
			// China partition uses CNY rather than USD.
			if strings.HasPrefix(r, "cn-") {
				continue
			}
			if !v1.ValidRegion(r) {
				continue
			}
			regions = append(regions, r)
		}
		if len(regions) == 0 {
			return errors.New("region index contains no valid regions")
		}
		sort.Strings(regions)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s region_index: %w", OfferEC2, err)
	}
	return regions, nil
}

// FetchRegion downloads and parses the EC2 and RDS price lists of one region.
// Bodies stream straight into the parsers: the EC2 files are far too large to
// hold in memory.
func (f *Fetcher) FetchRegion(ctx context.Context, region string, engines []EngineMapping) (RegionData, error) {
	if !v1.ValidRegion(region) {
		return RegionData{}, fmt.Errorf("invalid region %q", region)
	}
	data := RegionData{Region: region}

	for _, offer := range []string{OfferEC2, OfferRDS} {
		url := f.priceListURL(offer, region)
		var (
			rates VariantRates
			entry v1.SourceEntry
		)
		err := f.fetch(ctx, http.MethodGet, url, func(_ http.Header, body io.Reader) error {
			var err error
			if offer == OfferEC2 {
				rates, entry, err = ParseEC2PriceList(body)
			} else {
				rates, entry, err = ParseRDSPriceList(body, engines)
			}
			return err
		})
		if err != nil {
			return RegionData{}, fmt.Errorf("%s %s: %w", offer, region, err)
		}

		entry.URL = url
		data.Sources = append(data.Sources, entry)
		if offer == OfferEC2 {
			data.EC2 = rates
		} else {
			data.RDS = rates
		}
	}
	return data, nil
}

// FetchSpot downloads and parses the Spot Advisor file, which covers all regions.
func (f *Fetcher) FetchSpot(ctx context.Context) (SpotAdvisor, v1.SourceEntry, error) {
	var (
		spot  SpotAdvisor
		entry v1.SourceEntry
	)
	err := f.fetch(ctx, http.MethodGet, f.SpotURL, func(h http.Header, body io.Reader) error {
		modified, err := lastModified(h)
		if err != nil {
			return err
		}
		spot, entry, err = ParseSpotAdvisor(body, modified)
		return err
	})
	if err != nil {
		return nil, v1.SourceEntry{}, fmt.Errorf("%s: %w", OfferSpot, err)
	}
	entry.URL = f.SpotURL
	return spot, entry, nil
}

// FetchLatest queries the lightweight EC2 and RDS region_index.json endpoints
// for anchorRegion and issues a HEAD request for Spot Advisor, returning the
// upstream source versions without downloading the full regional price lists.
func (f *Fetcher) FetchLatest(ctx context.Context, anchorRegion string) (LatestVersions, error) {
	if !v1.ValidRegion(anchorRegion) {
		return LatestVersions{}, fmt.Errorf("invalid anchor region %q", anchorRegion)
	}

	ec2Ver, err := f.fetchOfferVersion(ctx, OfferEC2, anchorRegion)
	if err != nil {
		return LatestVersions{}, err
	}
	rdsVer, err := f.fetchOfferVersion(ctx, OfferRDS, anchorRegion)
	if err != nil {
		return LatestVersions{}, err
	}
	spotVer, err := f.fetchSpotVersion(ctx)
	if err != nil {
		return LatestVersions{}, err
	}

	return LatestVersions{
		AnchorRegion: anchorRegion,
		AmazonEC2:    ec2Ver,
		AmazonRDS:    rdsVer,
		SpotAdvisor:  spotVer,
	}, nil
}

func (f *Fetcher) fetchOfferVersion(ctx context.Context, offer, anchorRegion string) (string, error) {
	url := f.regionIndexURL(offer)
	var version string
	err := f.fetch(ctx, http.MethodGet, url, func(_ http.Header, body io.Reader) error {
		var doc regionIndexDocument
		if err := json.NewDecoder(body).Decode(&doc); err != nil {
			return fmt.Errorf("decode region_index: %w", wrapEOF(err))
		}
		entry, ok := doc.Regions[anchorRegion]
		if !ok {
			return fmt.Errorf("anchor region %q not found in region index", anchorRegion)
		}
		ver, err := extractVersionFromRegionURL(anchorRegion, entry.CurrentVersionURL)
		if err != nil {
			return err
		}
		version = ver
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%s region_index: %w", offer, err)
	}
	return version, nil
}

func (f *Fetcher) fetchSpotVersion(ctx context.Context) (string, error) {
	var published string
	err := f.fetch(ctx, http.MethodHead, f.SpotURL, func(h http.Header, _ io.Reader) error {
		modified, err := lastModified(h)
		if err != nil {
			return err
		}
		published = modified.UTC().Format(dateLayout)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", OfferSpot, err)
	}
	return published, nil
}

// extractVersionFromRegionURL extracts the version segment from an AWS
// region_index.json currentVersionUrl such as
// "/offers/v1.0/aws/AmazonEC2/20261214215958/us-east-1/index.json".
func extractVersionFromRegionURL(region, rawURL string) (string, error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(rawURL, "/"))
	if trimmed == "" {
		return "", fmt.Errorf("anchor region %q has empty currentVersionUrl", region)
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 || parts[len(parts)-1] != "index.json" || parts[len(parts)-2] != region {
		return "", fmt.Errorf("unexpected currentVersionUrl %q for anchor region %q", rawURL, region)
	}
	version := parts[len(parts)-3]
	if version == "" || strings.EqualFold(version, "current") {
		return "", fmt.Errorf("currentVersionUrl %q for anchor region %q does not contain a pinned version", rawURL, region)
	}
	return version, nil
}

func lastModified(h http.Header) (time.Time, error) {
	raw := h.Get("Last-Modified")
	if raw == "" {
		// The Spot Advisor file has no date of its own, so without this header
		// the card could not record when its data is from.
		return time.Time{}, errors.New("spot advisor response has no Last-Modified header")
	}
	t, err := http.ParseTime(raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("spot advisor Last-Modified %q: %w", raw, err)
	}
	return t, nil
}

// fetch runs one request. The client has already retried network errors and
// 5xx responses; only a body cut off mid-transfer is re-requested here, and
// anything else (404, a parse or guard failure) is deterministic and returned
// at once.
func (f *Fetcher) fetch(ctx context.Context, method, url string, consume func(http.Header, io.Reader) error) error {
	// A negative count would skip the loop and leave lastErr nil, reporting an
	// attempt that never happened.
	maxRetries := max(f.MaxBodyRetries, 0)
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 && f.BodyRetryDelay > 0 {
			select {
			case <-time.After(f.BodyRetryDelay * time.Duration(attempt)):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		retry, err := f.attempt(ctx, method, url, consume)
		if err == nil {
			return nil
		}
		if !retry {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("giving up after %d attempts: %w", maxRetries+1, lastErr)
}

// attempt reports retry=true only for a transport failure while reading the
// body. Everything else (request errors, non-200 statuses, parse errors) is
// final here.
func (f *Fetcher) attempt(ctx context.Context, method, url string, consume func(http.Header, io.Reader) error) (retry bool, err error) {
	parentCtx := ctx
	// The deadline must outlive consume: it is the only limit on a download that
	// stalls while its body is read, because the client has no timeout of its own.
	if f.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.RequestTimeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return false, fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false, &HTTPStatusError{
			Method:     method,
			URL:        url,
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
		}
	}

	body := &trackedReader{r: resp.Body}
	if err := consume(resp.Header, body); err != nil {
		// A parser reports a cut-off file as a generic decode error; the
		// transport error underneath is what says it was only a flaky transfer.
		// Stop immediately if the caller's context was cancelled.
		return parentCtx.Err() == nil && body.err != nil && !errors.Is(body.err, io.EOF), fmt.Errorf("%s %s: %w", method, url, err)
	}
	return false, nil
}

// trackedReader remembers the first non-EOF read error so attempt can tell a
// transfer failure from a genuinely malformed file.
type trackedReader struct {
	r   io.Reader
	err error
}

func (t *trackedReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && t.err == nil {
		t.err = err
	}
	return n, err
}
