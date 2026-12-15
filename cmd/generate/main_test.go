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
	regionIndex := []byte(`{"formatVersion":"v1.0","regions":{"us-east-1":{},"eu-west-1":{},"ap-east-2":{},"cn-north-1":{}}}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/offers/v1.0/aws/AmazonEC2/current/region_index.json":
			_, _ = w.Write(regionIndex)
		case "/offers/v1.0/aws/AmazonEC2/current/us-east-1/index.json",
			"/offers/v1.0/aws/AmazonEC2/current/eu-west-1/index.json":
			_, _ = w.Write(ec2)
		case "/offers/v1.0/aws/AmazonRDS/current/us-east-1/index.json",
			"/offers/v1.0/aws/AmazonRDS/current/eu-west-1/index.json":
			_, _ = w.Write(rds)
		case "/spot-advisor-data.json":
			w.Header().Set("Last-Modified", "Fri, 20 Mar 2026 23:38:55 GMT")
			_, _ = w.Write(spot)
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
