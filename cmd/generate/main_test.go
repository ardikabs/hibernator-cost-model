/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ardikabs/hibernator-cost-model/internal/aws"
	v1 "github.com/ardikabs/hibernator/api/costmodel/v1"
)

func readSeedFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "aws", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func newMockPricingServer(t *testing.T) *httptest.Server {
	t.Helper()
	ec2 := readSeedFixture(t, "ec2-excerpt.json")
	rds := readSeedFixture(t, "rds-excerpt.json")
	spot := readSeedFixture(t, "spot-excerpt.json")
	ec2RegionIndex := []byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/us-east-1/index.json"},"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/eu-west-1/index.json"},"ap-east-2":{"regionCode":"ap-east-2","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/ap-east-2/index.json"},"cn-north-1":{}}}`)
	rdsRegionIndex := []byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/us-east-1/index.json"},"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/eu-west-1/index.json"}}}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/offers/v1.0/aws/AmazonEC2/current/region_index.json":
			_, _ = w.Write(ec2RegionIndex)
		case "/offers/v1.0/aws/AmazonRDS/current/region_index.json":
			_, _ = w.Write(rdsRegionIndex)
		case "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json",
			"/offers/v1.0/aws/AmazonEC2/current/eu-west-1/index.json":
			_, _ = w.Write(ec2)
		case "/offers/v1.0/aws/AmazonRDS/current/us-east-1/index.json",
			"/offers/v1.0/aws/AmazonRDS/current/eu-west-1/index.json":
			_, _ = w.Write(rds)
		case "/spot-advisor-data.json":
			w.Header().Set("Last-Modified", "Fri, 20 Mar 2026 23:38:55 GMT")
			if r.Method != http.MethodHead {
				_, _ = w.Write(spot)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGenerate_EndToEndAllRegionsSkips404(t *testing.T) {
	srv := newMockPricingServer(t)
	outDir := t.TempDir()

	fetcher := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{
		RetryMax:     1,
		RetryWaitMin: time.Millisecond,
		RetryWaitMax: 2 * time.Millisecond,
	}))
	fetcher.BaseURL = srv.URL
	fetcher.SpotURL = srv.URL + "/spot-advisor-data.json"
	fetcher.BodyRetryDelay = 0

	var stdout, stderr bytes.Buffer
	cfg := config{
		outputDir:   outDir,
		regions:     "all",
		concurrency: 2,
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	if err := runWithFetcher(context.Background(), cfg, fetcher, now, &stdout, &stderr); err != nil {
		t.Fatalf("runWithFetcher: %v\nstderr: %s", err, stderr.String())
	}

	if !strings.Contains(stderr.String(), "ap-east-2") {
		t.Errorf("expected warning for skipped 404 region ap-east-2, stderr=%q", stderr.String())
	}

	manifestRaw, err := os.ReadFile(filepath.Join(outDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest v1.Manifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if err := v1.ValidateManifest(manifest); err != nil {
		t.Fatalf("ValidateManifest: %v", err)
	}
	wantRegions := []string{"eu-west-1", "us-east-1"}
	if !reflect.DeepEqual(manifest.Providers["aws"].Regions, wantRegions) {
		t.Errorf("manifest regions = %v, want %v", manifest.Providers["aws"].Regions, wantRegions)
	}

	for _, region := range wantRegions {
		raw, err := os.ReadFile(filepath.Join(outDir, "aws", region+".json"))
		if err != nil {
			t.Fatalf("read %s.json: %v", region, err)
		}
		var card v1.RateCard
		if err := json.Unmarshal(raw, &card); err != nil {
			t.Fatalf("unmarshal %s.json: %v", region, err)
		}
		if err := v1.ValidateRateCard(region, card); err != nil {
			t.Fatalf("ValidateRateCard(%s): %v", region, err)
		}
	}

	if _, err := os.Stat(filepath.Join(outDir, "aws", "ap-east-2.json")); !os.IsNotExist(err) {
		t.Errorf("404 region ap-east-2 should not produce a file")
	}
}

func TestGenerate_ExplicitRegionsFailsOn404(t *testing.T) {
	srv := newMockPricingServer(t)
	outDir := t.TempDir()

	fetcher := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{RetryMax: 0}))
	fetcher.BaseURL = srv.URL
	fetcher.SpotURL = srv.URL + "/spot-advisor-data.json"
	fetcher.BodyRetryDelay = 0

	var stdout, stderr bytes.Buffer
	cfg := config{
		outputDir:   outDir,
		regions:     "us-east-1,ap-east-2",
		concurrency: 2,
	}

	err := runWithFetcher(context.Background(), cfg, fetcher, time.Now().UTC(), &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "ap-east-2") {
		t.Fatalf("expected failure naming ap-east-2, got %v", err)
	}
}

func TestGenerate_PreviousDirRetentionCheck(t *testing.T) {
	srv := newMockPricingServer(t)
	prevDir := t.TempDir()
	outDir := t.TempDir()

	// Seed a previous us-east-1 rate card with 20 EC2 SKUs so the 1-SKU excerpt fails the 90% floor.
	prevEC2 := map[string]float64{}
	for i := 0; i < 20; i++ {
		prevEC2[string(rune('a'+i))+".large"] = 0.1
	}
	prevCard := v1.RateCard{
		SchemaVersion: v1.SchemaVersion,
		Provider:      "aws",
		Version:       "2026-12-10",
		Currency:      "USD",
		DefaultRegion: "us-east-1",
		Services: map[string]v1.ServiceRates{
			"ec2": {Variants: map[string]map[string]map[string]float64{"os=linux": {"us-east-1": prevEC2}}},
			"rds": {Variants: map[string]map[string]map[string]float64{"engine=mysql,multiAZ=false": {"us-east-1": {"db.m5.large": 0.171}}}},
		},
		Source: &v1.RateCardSource{Entries: []v1.SourceEntry{{Offer: "AmazonEC2", URL: "https://example", PublishedAt: "2026-12-10"}}},
	}
	raw, err := v1.MarshalJSON(prevCard, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(prevDir, "aws"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prevDir, "aws", "us-east-1.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	fetcher := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{RetryMax: 0}))
	fetcher.BaseURL = srv.URL
	fetcher.SpotURL = srv.URL + "/spot-advisor-data.json"
	fetcher.BodyRetryDelay = 0

	var stdout, stderr bytes.Buffer
	cfg := config{
		outputDir:   outDir,
		regions:     "us-east-1",
		concurrency: 1,
		previousDir: prevDir,
	}

	err = runWithFetcher(context.Background(), cfg, fetcher, time.Now().UTC(), &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "retention") {
		t.Fatalf("expected retention error, got %v", err)
	}
}

func TestGenerate_LatestFileSkipsWhenUpToDate(t *testing.T) {
	srv := newMockPricingServer(t)
	outDir := t.TempDir()
	latestPath := filepath.Join(t.TempDir(), "LATEST")
	initial := "AmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n"
	if err := os.WriteFile(latestPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	fetcher := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{RetryMax: 0}))
	fetcher.BaseURL = srv.URL
	fetcher.SpotURL = srv.URL + "/spot-advisor-data.json"
	fetcher.BodyRetryDelay = 0

	var stdout, stderr bytes.Buffer
	cfg := config{
		outputDir:    outDir,
		regions:      "us-east-1",
		concurrency:  1,
		latestFile:   latestPath,
		anchorRegion: "us-east-1",
	}

	if err := runWithFetcher(context.Background(), cfg, fetcher, time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
		t.Fatalf("runWithFetcher: %v", err)
	}
	if !strings.Contains(stdout.String(), "up to date (anchor=us-east-1)") {
		t.Errorf("stdout = %q, want up to date notice", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(outDir, "manifest.json")); !os.IsNotExist(err) {
		t.Errorf("manifest.json should not be generated when up to date")
	}
}

func TestGenerate_LatestFileBuildsOnChangeOrMissingOrForce(t *testing.T) {
	cases := []struct {
		name         string
		initial      string // empty means file does not exist
		anchorRegion string
		force        bool
		wantLog      string
	}{
		{
			name:         "missing LATEST generates and writes file",
			initial:      "",
			anchorRegion: "", // defaults to us-east-1
			wantLog:      "not found; generating fresh rate cards (anchor=us-east-1)",
		},
		{
			name:         "EC2 change triggers rebuild",
			initial:      "AmazonEC2=20261201000000\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n",
			anchorRegion: "us-east-1",
			wantLog:      "AmazonEC2: 20261201000000 -> 20261214215958",
		},
		{
			name:         "RDS change triggers rebuild",
			initial:      "AmazonEC2=20261214215958\nAmazonRDS=20261201000000\nSpotAdvisor=2026-03-20\n",
			anchorRegion: "eu-west-1",
			wantLog:      "AmazonRDS: 20261201000000 -> 20261214210433",
		},
		{
			name:         "SpotAdvisor change triggers rebuild",
			initial:      "AmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-01-01\n",
			anchorRegion: "us-east-1",
			wantLog:      "SpotAdvisor: 2026-01-01 -> 2026-03-20",
		},
		{
			name:         "force bypasses matching LATEST",
			initial:      "AmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n",
			anchorRegion: "us-east-1",
			force:        true,
			wantLog:      "forcing generation (anchor=us-east-1)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newMockPricingServer(t)
			outDir := t.TempDir()
			latestPath := filepath.Join(t.TempDir(), "LATEST")
			if tc.initial != "" {
				if err := os.WriteFile(latestPath, []byte(tc.initial), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			fetcher := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{RetryMax: 0}))
			fetcher.BaseURL = srv.URL
			fetcher.SpotURL = srv.URL + "/spot-advisor-data.json"
			fetcher.BodyRetryDelay = 0

			var stdout, stderr bytes.Buffer
			cfg := config{
				outputDir:    outDir,
				regions:      "us-east-1,eu-west-1",
				concurrency:  2,
				latestFile:   latestPath,
				anchorRegion: tc.anchorRegion,
				force:        tc.force,
			}

			if err := runWithFetcher(context.Background(), cfg, fetcher, time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
				t.Fatalf("runWithFetcher: %v\nstderr: %s", err, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantLog) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantLog)
			}
			if _, err := os.Stat(filepath.Join(outDir, "manifest.json")); err != nil {
				t.Fatalf("manifest.json missing after rebuild: %v", err)
			}

			gotLatest, exists, err := aws.ReadLatestFile(latestPath)
			if err != nil || !exists {
				t.Fatalf("ReadLatestFile: exists=%v err=%v", exists, err)
			}
			wantAnchor := tc.anchorRegion
			if wantAnchor == "" {
				wantAnchor = aws.DefaultAnchorRegion
			}
			wantLatest := aws.LatestVersions{
				AnchorRegion: wantAnchor,
				AmazonEC2:    "20261214215958",
				AmazonRDS:    "20261214210433",
				SpotAdvisor:  "2026-03-20",
			}
			if gotLatest != wantLatest {
				t.Errorf("updated LATEST = %+v, want %+v", gotLatest, wantLatest)
			}
		})
	}
}

func TestGenerate_LatestFileCustomAnchorNotInTargetRegions(t *testing.T) {
	ec2 := readSeedFixture(t, "ec2-excerpt.json")
	rds := readSeedFixture(t, "rds-excerpt.json")
	spot := readSeedFixture(t, "spot-excerpt.json")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/offers/v1.0/aws/AmazonEC2/current/region_index.json":
			_, _ = w.Write([]byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/us-east-1/index.json"},"ap-southeast-3":{"regionCode":"ap-southeast-3","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261220000001/ap-southeast-3/index.json"}}}`))
		case "/offers/v1.0/aws/AmazonRDS/current/region_index.json":
			_, _ = w.Write([]byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/us-east-1/index.json"},"ap-southeast-3":{"regionCode":"ap-southeast-3","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261220000002/ap-southeast-3/index.json"}}}`))
		case "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json":
			_, _ = w.Write(ec2)
		case "/offers/v1.0/aws/AmazonRDS/current/us-east-1/index.json":
			_, _ = w.Write(rds)
		case "/spot-advisor-data.json":
			w.Header().Set("Last-Modified", "Fri, 20 Mar 2026 23:38:55 GMT")
			if r.Method != http.MethodHead {
				_, _ = w.Write(spot)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	outDir := t.TempDir()
	latestPath := filepath.Join(t.TempDir(), "LATEST")

	fetcher := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{RetryMax: 0}))
	fetcher.BaseURL = srv.URL
	fetcher.SpotURL = srv.URL + "/spot-advisor-data.json"
	fetcher.BodyRetryDelay = 0

	var stdout, stderr bytes.Buffer
	cfg := config{
		outputDir:    outDir,
		regions:      "us-east-1",
		concurrency:  1,
		latestFile:   latestPath,
		anchorRegion: "ap-southeast-3",
	}

	if err := runWithFetcher(context.Background(), cfg, fetcher, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
		t.Fatalf("runWithFetcher: %v", err)
	}

	got, exists, err := aws.ReadLatestFile(latestPath)
	if err != nil || !exists {
		t.Fatalf("ReadLatestFile: exists=%v err=%v", exists, err)
	}
	want := aws.LatestVersions{
		AnchorRegion: "ap-southeast-3",
		AmazonEC2:    "20261220000001",
		AmazonRDS:    "20261220000002",
		SpotAdvisor:  "2026-03-20",
	}
	if got != want {
		t.Errorf("LATEST = %+v, want anchor versions %+v", got, want)
	}
}

func TestGenerate_LatestFileAnchorRegionFallbackAndInformationalChange(t *testing.T) {
	ec2 := readSeedFixture(t, "ec2-excerpt.json")
	rds := readSeedFixture(t, "rds-excerpt.json")
	spot := readSeedFixture(t, "spot-excerpt.json")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/offers/v1.0/aws/AmazonEC2/current/region_index.json":
			_, _ = w.Write([]byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/us-east-1/index.json"},"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261214215958/eu-west-1/index.json"},"ap-southeast-3":{"regionCode":"ap-southeast-3","currentVersionUrl":"/offers/v1.0/aws/AmazonEC2/20261220000001/ap-southeast-3/index.json"}}}`))
		case "/offers/v1.0/aws/AmazonRDS/current/region_index.json":
			_, _ = w.Write([]byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{"regionCode":"us-east-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/us-east-1/index.json"},"eu-west-1":{"regionCode":"eu-west-1","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261214210433/eu-west-1/index.json"},"ap-southeast-3":{"regionCode":"ap-southeast-3","currentVersionUrl":"/offers/v1.0/aws/AmazonRDS/20261220000002/ap-southeast-3/index.json"}}}`))
		case "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json":
			_, _ = w.Write(ec2)
		case "/offers/v1.0/aws/AmazonRDS/current/us-east-1/index.json":
			_, _ = w.Write(rds)
		case "/spot-advisor-data.json":
			w.Header().Set("Last-Modified", "Fri, 20 Mar 2026 23:38:55 GMT")
			if r.Method != http.MethodHead {
				_, _ = w.Write(spot)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	newFetcher := func() *aws.Fetcher {
		f := aws.NewFetcher(aws.NewHTTPClientWithConfig(aws.HTTPClientConfig{RetryMax: 0}))
		f.BaseURL = srv.URL
		f.SpotURL = srv.URL + "/spot-advisor-data.json"
		f.BodyRetryDelay = 0
		return f
	}

	t.Run("omitted anchor-region falls back to LATEST AnchorRegion and skips when up to date", func(t *testing.T) {
		outDir := t.TempDir()
		latestPath := filepath.Join(t.TempDir(), "LATEST")
		initial := "AnchorRegion=ap-southeast-3\nAmazonEC2=20261220000001\nAmazonRDS=20261220000002\nSpotAdvisor=2026-03-20\n"
		if err := os.WriteFile(latestPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		cfg := config{
			outputDir:   outDir,
			regions:     "us-east-1",
			concurrency: 1,
			latestFile:  latestPath,
		}
		if err := runWithFetcher(context.Background(), cfg, newFetcher(), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
			t.Fatalf("runWithFetcher: %v", err)
		}
		if !strings.Contains(stdout.String(), "up to date (anchor=ap-southeast-3)") {
			t.Errorf("stdout = %q, want up to date for ap-southeast-3", stdout.String())
		}
		if _, err := os.Stat(filepath.Join(outDir, "manifest.json")); !os.IsNotExist(err) {
			t.Errorf("manifest.json should not be generated when up to date")
		}
	})

	t.Run("anchor-region override with matching offers skips and reports informational change", func(t *testing.T) {
		outDir := t.TempDir()
		latestPath := filepath.Join(t.TempDir(), "LATEST")
		initial := "AnchorRegion=eu-west-1\nAmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n"
		if err := os.WriteFile(latestPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		cfg := config{
			outputDir:    outDir,
			regions:      "us-east-1",
			concurrency:  1,
			latestFile:   latestPath,
			anchorRegion: "us-east-1",
		}
		if err := runWithFetcher(context.Background(), cfg, newFetcher(), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
			t.Fatalf("runWithFetcher: %v", err)
		}
		if !strings.Contains(stdout.String(), "up to date (anchor=us-east-1, changed from eu-west-1)") {
			t.Errorf("stdout = %q, want informational anchor change notice", stdout.String())
		}
		if _, err := os.Stat(filepath.Join(outDir, "manifest.json")); !os.IsNotExist(err) {
			t.Errorf("manifest.json should not be generated when only AnchorRegion changed")
		}
	})

	t.Run("anchor-region override on rebuild reports change and updates recorded AnchorRegion", func(t *testing.T) {
		outDir := t.TempDir()
		latestPath := filepath.Join(t.TempDir(), "LATEST")
		initial := "AnchorRegion=ap-southeast-3\nAmazonEC2=20261201000000\nAmazonRDS=20261220000002\nSpotAdvisor=2026-03-20\n"
		if err := os.WriteFile(latestPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		cfg := config{
			outputDir:    outDir,
			regions:      "us-east-1",
			concurrency:  1,
			latestFile:   latestPath,
			anchorRegion: "us-east-1",
		}
		if err := runWithFetcher(context.Background(), cfg, newFetcher(), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
			t.Fatalf("runWithFetcher: %v", err)
		}
		if !strings.Contains(stdout.String(), "upstream changes detected (anchor=us-east-1, changed from ap-southeast-3)") {
			t.Errorf("stdout = %q, want anchor change notice on rebuild", stdout.String())
		}
		if !strings.Contains(stdout.String(), "updated "+latestPath+" (anchor=us-east-1, changed from ap-southeast-3)") {
			t.Errorf("stdout = %q, want updated LATEST notice with anchor change", stdout.String())
		}

		got, exists, err := aws.ReadLatestFile(latestPath)
		if err != nil || !exists {
			t.Fatalf("ReadLatestFile: exists=%v err=%v", exists, err)
		}
		want := aws.LatestVersions{
			AnchorRegion: "us-east-1",
			AmazonEC2:    "20261214215958",
			AmazonRDS:    "20261214210433",
			SpotAdvisor:  "2026-03-20",
		}
		if got != want {
			t.Errorf("updated LATEST = %+v, want %+v", got, want)
		}
	})

	t.Run("invalid AnchorRegion in LATEST errors when omitted and is overridden by explicit flag", func(t *testing.T) {
		latestPath := filepath.Join(t.TempDir(), "LATEST")
		initial := "AnchorRegion=../bad\nAmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n"
		if err := os.WriteFile(latestPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		err := runWithFetcher(context.Background(), config{
			outputDir:   t.TempDir(),
			regions:     "us-east-1",
			concurrency: 1,
			latestFile:  latestPath,
		}, newFetcher(), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "invalid anchor-region") {
			t.Fatalf("expected invalid anchor-region error, got %v", err)
		}

		stdout.Reset()
		stderr.Reset()
		if err := runWithFetcher(context.Background(), config{
			outputDir:    t.TempDir(),
			regions:      "us-east-1",
			concurrency:  1,
			latestFile:   latestPath,
			anchorRegion: "us-east-1",
		}, newFetcher(), time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), &stdout, &stderr); err != nil {
			t.Fatalf("explicit override failed: %v", err)
		}
	})
}
