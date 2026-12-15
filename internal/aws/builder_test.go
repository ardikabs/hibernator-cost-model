/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package aws

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	v1 "github.com/ardikabs/hibernator/api/costmodel/v1"
)

const (
	keyLinux   = "os=linux"
	keyWindows = "os=windows"
	keyMySQL   = "engine=mysql,multiAZ=false"
)

var sliceSpotSource = v1.SourceEntry{
	Offer:       OfferSpot,
	URL:         "https://spot.example/spot-advisor-data.json",
	PublishedAt: "2026-12-13",
}

func sliceSpot() SpotAdvisor {
	return SpotAdvisor{
		"us-east-1":  {"linux": {"m5.large": 60, "m5.xlarge": 50}},
		"eu-west-1":  {"linux": {"m5.large": 70}},
		"ap-south-1": {"linux": {"m5.large": 80}},
	}
}

func sliceData(region string, base float64, n int) RegionData {
	linux := map[string]float64{}
	mysql := map[string]float64{}
	for i := 0; i < n; i++ {
		linux[fmt.Sprintf("m5.s%d", i)] = base + float64(i)*0.01
		mysql[fmt.Sprintf("db.r5.s%d", i)] = base*2 + float64(i)*0.01
	}
	linux["m5.large"] = base
	linux["m5.xlarge"] = base * 2
	mysql["db.r5.large"] = base * 3
	return RegionData{
		Region: region,
		EC2:    VariantRates{keyLinux: linux},
		RDS:    VariantRates{keyMySQL: mysql},
		Sources: []v1.SourceEntry{
			{Offer: OfferEC2, URL: "https://pricing.example/AmazonEC2/" + region + "/index.json", Version: "e1", PublishedAt: "2026-12-14T21:59:58Z"},
			{Offer: OfferRDS, URL: "https://pricing.example/AmazonRDS/" + region + "/index.json", Version: "r1", PublishedAt: "2026-12-14T21:04:33Z"},
		},
	}
}

func mustSlice(t *testing.T, region string, base float64, n int) v1.RateCard {
	t.Helper()
	slice, _, err := BuildRegionSlice(region, sliceData(region, base, n), sliceSpot(), sliceSpotSource, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice(%s): %v", region, err)
	}
	return slice
}

func regionKeys(svc v1.ServiceRates) []string {
	set := map[string]struct{}{}
	for _, byRegion := range svc.Variants {
		for region := range byRegion {
			set[region] = struct{}{}
		}
	}
	for region := range svc.SpotDiscountPct {
		set[region] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for region := range set {
		out = append(out, region)
	}
	sort.Strings(out)
	return out
}

func TestBuildRegionSlice_OnlyRequestedRegion(t *testing.T) {
	slice := mustSlice(t, "eu-west-1", 0.1, 3)

	if slice.SchemaVersion != v1.SchemaVersion {
		t.Errorf("SchemaVersion = %q, want %q", slice.SchemaVersion, v1.SchemaVersion)
	}
	if slice.Provider != "aws" || slice.Currency != "USD" {
		t.Errorf("provider/currency = %q/%q", slice.Provider, slice.Currency)
	}
	if slice.DefaultRegion != "eu-west-1" {
		t.Errorf("DefaultRegion = %q, want eu-west-1", slice.DefaultRegion)
	}
	for name, svc := range slice.Services {
		if got := regionKeys(svc); !reflect.DeepEqual(got, []string{"eu-west-1"}) {
			t.Errorf("%s region keys = %v, want only eu-west-1", name, got)
		}
	}

	ec2 := slice.Services["ec2"]
	if got := ec2.Variants[keyLinux]["eu-west-1"]["m5.large"]; got != 0.1 {
		t.Errorf("ec2 m5.large = %v, want 0.1", got)
	}
	if got := ec2.SpotDiscountPct["eu-west-1"]["linux"]["m5.large"]; got != 70 {
		t.Errorf("spot m5.large = %v, want 70", got)
	}
	if got := slice.Services["rds"].Variants[keyMySQL]["eu-west-1"]["db.r5.large"]; got != 0.3 {
		t.Errorf("rds db.r5.large = %v, want 0.3", got)
	}

	var offers []string
	for _, e := range slice.Source.Entries {
		offers = append(offers, e.Offer)
	}
	if !reflect.DeepEqual(offers, []string{OfferEC2, OfferRDS, OfferSpot}) {
		t.Errorf("source offers = %v", offers)
	}
	if slice.Version != "2026-12-14" {
		t.Errorf("Version = %q, want 2026-12-14", slice.Version)
	}
}

func TestBuildRegionSlice_Layout(t *testing.T) {
	data := sliceData("us-east-1", 0.1, 3)
	data.EC2[keyWindows] = map[string]float64{"m5.large": 0.2}

	slice, _, err := BuildRegionSlice("us-east-1", data, sliceSpot(), sliceSpotSource, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}

	ec2 := slice.Services["ec2"]
	if !reflect.DeepEqual(ec2.VariantDimensions, []string{"os"}) || ec2.VariantDefaults["os"] != "linux" {
		t.Errorf("ec2 dims/defaults = %v %v", ec2.VariantDimensions, ec2.VariantDefaults)
	}
	if got := ec2.Variants[keyWindows]["us-east-1"]["m5.large"]; got != 0.2 {
		t.Errorf("windows m5.large = %v, want 0.2", got)
	}

	rds := slice.Services["rds"]
	if !reflect.DeepEqual(rds.VariantDimensions, []string{"engine", "multiAZ"}) ||
		rds.VariantDefaults["engine"] != "mysql" || rds.VariantDefaults["multiAZ"] != "false" {
		t.Errorf("rds dims/defaults = %v %v", rds.VariantDimensions, rds.VariantDefaults)
	}
	if len(rds.SpotDiscountPct) != 0 {
		t.Error("spot must only be emitted for ec2")
	}
}

func TestBuildRegionSlice_SpotRestrictedAndZeroDropped(t *testing.T) {
	data := sliceData("us-east-1", 0.1, 2)
	data.EC2[keyWindows] = map[string]float64{"m5.large": 0.2}
	adv := SpotAdvisor{
		"us-east-1": {
			"linux":   {"m5.large": 60, "m5.s0": 0, "ghost.large": 50},
			"windows": {"m5.large": 30},
		},
		"ap-south-1": {"linux": {"m5.large": 80}},
	}

	slice, _, err := BuildRegionSlice("us-east-1", data, adv, sliceSpotSource, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	spot := slice.Services["ec2"].SpotDiscountPct
	if spot["us-east-1"]["linux"]["m5.large"] != 60 || spot["us-east-1"]["windows"]["m5.large"] != 30 {
		t.Errorf("spot = %v", spot)
	}
	if _, ok := spot["us-east-1"]["linux"]["m5.s0"]; ok {
		t.Error("0% discount must be dropped")
	}
	if _, ok := spot["us-east-1"]["linux"]["ghost.large"]; ok {
		t.Error("spot for SKU without on-demand rate must be dropped")
	}
	if _, ok := spot["ap-south-1"]; ok {
		t.Error("spot for another region must be dropped")
	}

	for _, badPct := range []float64{-1, 101} {
		badAdv := SpotAdvisor{"us-east-1": {"linux": {"m5.large": badPct}}}
		if _, _, err := BuildRegionSlice("us-east-1", data, badAdv, sliceSpotSource, nil); err == nil {
			t.Errorf("BuildRegionSlice accepted spot pct %v", badPct)
		}
	}
}

func TestBuildRegionSlice_RoundsToFourDecimals(t *testing.T) {
	data := sliceData("us-east-1", 0.1, 1)
	data.EC2[keyLinux]["m5.large"] = 0.1234567
	data.EC2[keyLinux]["m5.tiny"] = 0.00001 // rounds to 0, must be dropped

	slice, _, err := BuildRegionSlice("us-east-1", data, sliceSpot(), sliceSpotSource, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	if got := slice.Services["ec2"].Variants[keyLinux]["us-east-1"]["m5.large"]; got != 0.1235 {
		t.Errorf("rate = %v, want 0.1235", got)
	}
	if _, ok := slice.Services["ec2"].Variants[keyLinux]["us-east-1"]["m5.tiny"]; ok {
		t.Error("rate that rounds to zero must be dropped")
	}
}

func TestBuildRegionSlice_DeterministicAndNoHTMLEscaping(t *testing.T) {
	data := sliceData("us-east-1", 0.1, 20)
	data.Sources[0].URL = "https://pricing.example/index.json?a=1&b=2"

	var outs [2][]byte
	for i := range outs {
		_, raw, err := BuildRegionSlice("us-east-1", data, sliceSpot(), sliceSpotSource, nil)
		if err != nil {
			t.Fatalf("BuildRegionSlice: %v", err)
		}
		outs[i] = raw
	}
	if !bytes.Equal(outs[0], outs[1]) {
		t.Error("two builds of the same inputs differ")
	}
	if !bytes.HasSuffix(outs[0], []byte("}\n")) {
		t.Error("output must end with a trailing newline")
	}
	if !bytes.Contains(outs[0], []byte("\n  \"currency\": \"USD\"")) {
		t.Error("expected 2-space indent")
	}
	if !bytes.Contains(outs[0], []byte("a=1&b=2")) {
		t.Error("MarshalJSON must not HTML-escape '&' in URLs")
	}
	if bytes.Contains(outs[0], []byte("null")) {
		t.Error("serialized slice must not contain null")
	}
}

func TestBuildRegionSlice_WithoutSpotSourceStillShipsOnDemand(t *testing.T) {
	slice, _, err := BuildRegionSlice("us-east-1", sliceData("us-east-1", 0.1, 3), sliceSpot(), v1.SourceEntry{}, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}

	if len(slice.Services["ec2"].SpotDiscountPct) != 0 {
		t.Errorf("spot discounts = %v, want none", slice.Services["ec2"].SpotDiscountPct)
	}
	if got := slice.Services["ec2"].Variants[keyLinux]["us-east-1"]["m5.large"]; got != 0.1 {
		t.Errorf("ec2 m5.large = %v, want 0.1", got)
	}
	if len(slice.Source.Entries) != 2 {
		t.Fatalf("sources = %+v, want EC2 and RDS only", slice.Source.Entries)
	}
	for _, e := range slice.Source.Entries {
		if e.Offer == OfferSpot {
			t.Errorf("unexpected spot source %+v", e)
		}
	}
}

func TestBuildRegionSlice_RejectsBadRegionBeforeWork(t *testing.T) {
	cases := []struct {
		name, region string
		data         RegionData
		want         string
	}{
		{"path traversal", "../etc", sliceData("../etc", 0.1, 2), `invalid region "../etc"`},
		{"empty", "", sliceData("", 0.1, 2), "invalid region"},
		{"data for another region", "us-east-1", sliceData("eu-west-1", 0.1, 2), "eu-west-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := BuildRegionSlice(tc.region, tc.data, sliceSpot(), sliceSpotSource, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestBuildRegionSlice_EmptyRateSetsFail(t *testing.T) {
	noEC2 := sliceData("us-east-1", 0.1, 2)
	noEC2.EC2 = nil
	noRDS := sliceData("us-east-1", 0.1, 2)
	noRDS.RDS = VariantRates{}

	for name, data := range map[string]RegionData{"ec2": noEC2, "rds": noRDS} {
		t.Run(name, func(t *testing.T) {
			_, _, err := BuildRegionSlice("us-east-1", data, sliceSpot(), sliceSpotSource, nil)
			if err == nil || !strings.Contains(err.Error(), name+": no rates for region us-east-1") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestBuildRegionSlice_RetentionGuardAgainstPrevious(t *testing.T) {
	makeExact := func(n int) RegionData {
		ec2 := map[string]float64{}
		rds := map[string]float64{}
		for i := 0; i < n; i++ {
			ec2[fmt.Sprintf("m5.s%d", i)] = 0.1 + float64(i)*0.01
			rds[fmt.Sprintf("db.r5.s%d", i)] = 0.2 + float64(i)*0.01
		}
		return RegionData{
			Region: "us-east-1",
			EC2:    VariantRates{keyLinux: ec2},
			RDS:    VariantRates{keyMySQL: rds},
			Sources: []v1.SourceEntry{
				{Offer: OfferEC2, URL: "https://pricing.example/ec2", PublishedAt: "2026-12-14T00:00:00Z"},
				{Offer: OfferRDS, URL: "https://pricing.example/rds", PublishedAt: "2026-12-14T00:00:00Z"},
			},
		}
	}

	previous, _, err := BuildRegionSlice("us-east-1", makeExact(10), nil, v1.SourceEntry{}, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice(10): %v", err)
	}

	if _, _, err := BuildRegionSlice("us-east-1", makeExact(8), nil, v1.SourceEntry{}, &previous); err == nil || !strings.Contains(err.Error(), "retention") {
		t.Fatalf("8 of 10: err = %v, want a retention error", err)
	}

	if _, _, err := BuildRegionSlice("us-east-1", makeExact(9), nil, v1.SourceEntry{}, &previous); err != nil {
		t.Fatalf("9 of 10 should pass at 0.9: %v", err)
	}

	if _, _, err := BuildRegionSlice("us-east-1", makeExact(10), nil, v1.SourceEntry{}, &previous); err != nil {
		t.Fatalf("same SKU count must pass the guard: %v", err)
	}
}

func TestBuildRegionSlice_VersionFromNewestSource(t *testing.T) {
	data := sliceData("us-east-1", 0.1, 2)
	data.Sources = []v1.SourceEntry{
		{Offer: OfferRDS, URL: "https://rds/us-east-1", Version: "r1", PublishedAt: "2026-12-10T22:26:53Z"},
		{Offer: OfferEC2, URL: "https://ec2/us-east-1", Version: "e1", PublishedAt: "2026-12-11T01:02:03Z"},
	}
	spotSrc := v1.SourceEntry{Offer: OfferSpot, URL: "https://spot/x.json", PublishedAt: "2026-12-14"}

	card, _, err := BuildRegionSlice("us-east-1", data, sliceSpot(), spotSrc, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	if card.Version != "2026-12-14" {
		t.Errorf("version = %q, want 2026-12-14", card.Version)
	}

	spotSrc.PublishedAt = "2026-12-01"
	card, _, err = BuildRegionSlice("us-east-1", data, sliceSpot(), spotSrc, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	if card.Version != "2026-12-11" {
		t.Errorf("version = %q, want 2026-12-11 (RFC3339 truncated)", card.Version)
	}

	spotSrc.PublishedAt = "yesterday"
	if _, _, err := BuildRegionSlice("us-east-1", data, sliceSpot(), spotSrc, nil); err == nil {
		t.Error("expected error for unparsable publishedAt")
	}

	data.Sources = nil
	if _, _, err := BuildRegionSlice("us-east-1", data, nil, v1.SourceEntry{}, nil); err == nil {
		t.Error("expected error without sources")
	}
}

func TestBuildRegionSlice_SourcesSortedCopy(t *testing.T) {
	data := sliceData("us-east-1", 0.1, 2)
	data.Sources = []v1.SourceEntry{
		{Offer: OfferRDS, URL: "https://rds/us-east-1", PublishedAt: "2026-12-14"},
		{Offer: OfferEC2, URL: "https://ec2/us-east-1", PublishedAt: "2026-12-14"},
	}
	card, _, err := BuildRegionSlice("us-east-1", data, sliceSpot(), sliceSpotSource, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	var offers []string
	for _, e := range card.Source.Entries {
		offers = append(offers, e.Offer)
	}
	if !reflect.DeepEqual(offers, []string{OfferEC2, OfferRDS, OfferSpot}) {
		t.Errorf("offers = %v", offers)
	}
	if data.Sources[0].Offer != OfferRDS {
		t.Error("BuildRegionSlice must not reorder the caller's sources")
	}
}

func TestBuildRegionSlice_EnforcesSliceByteBudget(t *testing.T) {
	_, _, err := BuildRegionSlice("us-east-1", sliceData("us-east-1", 0.1, 70000), sliceSpot(), sliceSpotSource, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("err = %v, want the byte limit error", err)
	}
}

func TestMergeSourceEntries(t *testing.T) {
	byRegion := map[string][]v1.SourceEntry{
		"us-east-1": {
			{Offer: OfferEC2, URL: "https://pricing.example/ec2/us", PublishedAt: "2026-12-14T21:59:58Z"},
			{Offer: OfferSpot, URL: "https://spot.example/data.json", PublishedAt: "2026-12-13"},
		},
		"eu-west-1": {
			{Offer: OfferEC2, URL: "https://pricing.example/ec2/eu", PublishedAt: "2026-12-16T01:00:00Z"},
			{Offer: OfferSpot, URL: "https://spot.example/data.json", PublishedAt: "2026-12-15"},
		},
	}

	entries, version, err := mergeSourceEntries(byRegion)
	if err != nil {
		t.Fatalf("mergeSourceEntries: %v", err)
	}
	if version != "2026-12-16" {
		t.Errorf("version = %q, want 2026-12-16", version)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Offer+"|"+e.URL+"|"+e.PublishedAt)
	}
	want := []string{
		"AmazonEC2|https://pricing.example/ec2/eu|2026-12-16T01:00:00Z",
		"AmazonEC2|https://pricing.example/ec2/us|2026-12-14T21:59:58Z",
		"SpotAdvisor|https://spot.example/data.json|2026-12-15",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("entries =\n%v\nwant\n%v", got, want)
	}

	if _, _, err := mergeSourceEntries(nil); err == nil {
		t.Error("expected error for empty sources")
	}
	bad := map[string][]v1.SourceEntry{
		"us-east-1": {{Offer: OfferEC2, URL: "https://ec2", PublishedAt: "not-a-date"}},
	}
	if _, _, err := mergeSourceEntries(bad); err == nil {
		t.Error("expected error for malformed publishedAt")
	}
}

func TestBuildRegionSlice_FromFetchedFixtures(t *testing.T) {
	srv := newFakeAWS(t)
	f := srv.fetcher()
	data, err := f.FetchRegion(context.Background(), "eu-west-1", DefaultRDSEngines())
	if err != nil {
		t.Fatalf("FetchRegion: %v", err)
	}
	spot, spotEntry, err := f.FetchSpot(context.Background())
	if err != nil {
		t.Fatalf("FetchSpot: %v", err)
	}

	slice, _, err := BuildRegionSlice("eu-west-1", data, spot, spotEntry, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	if got := slice.Services["ec2"].Variants[keyLinux]["eu-west-1"]["m5.large"]; got != 0.096 {
		t.Errorf("m5.large = %v, want 0.096", got)
	}
	if got := slice.Services["ec2"].SpotDiscountPct["eu-west-1"]["linux"]["m5.large"]; got != 66 {
		t.Errorf("spot m5.large = %v, want 66", got)
	}
	wantURL := srv.URL + "/offers/v1.0/aws/AmazonEC2/current/eu-west-1/index.json"
	found := false
	for _, e := range slice.Source.Entries {
		found = found || e.URL == wantURL
	}
	if !found {
		t.Errorf("no source entry with the concrete region url %s in %+v", wantURL, slice.Source.Entries)
	}
}

func TestBuildManifest_AggregatesAndSorts(t *testing.T) {
	slices := map[string]v1.RateCard{
		"us-east-1": mustSlice(t, "us-east-1", 0.1, 2),
		"eu-west-1": mustSlice(t, "eu-west-1", 0.12, 2),
	}
	genAt := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	m, raw, err := BuildManifest("", genAt, slices)
	if err != nil {
		t.Fatalf("BuildManifest: %v", err)
	}
	if m.SchemaVersion != v1.SchemaVersion {
		t.Errorf("SchemaVersion = %q, want %q", m.SchemaVersion, v1.SchemaVersion)
	}
	if m.Version != "2026-12-14" {
		t.Errorf("Version = %q, want 2026-12-14", m.Version)
	}
	if m.GeneratedAt != "2026-12-15T12:00:00Z" {
		t.Errorf("GeneratedAt = %q, want 2026-12-15T12:00:00Z", m.GeneratedAt)
	}
	if !reflect.DeepEqual(m.Providers["aws"].Regions, []string{"eu-west-1", "us-east-1"}) {
		t.Errorf("regions = %v", m.Providers["aws"].Regions)
	}
	// 2 EC2 + 2 RDS + 1 deduplicated SpotAdvisor = 5 sources.
	if len(m.Providers["aws"].Sources) != 5 {
		t.Errorf("sources len = %d, want 5: %+v", len(m.Providers["aws"].Sources), m.Providers["aws"].Sources)
	}
	if !bytes.HasSuffix(raw, []byte("}\n")) {
		t.Error("manifest JSON must end with trailing newline")
	}

	// Explicit version override.
	m2, _, err := BuildManifest("2026-12-15", genAt, slices)
	if err != nil {
		t.Fatalf("BuildManifest override: %v", err)
	}
	if m2.Version != "2026-12-15" {
		t.Errorf("Version = %q, want 2026-12-15", m2.Version)
	}
}

func TestLoadPreviousSlice(t *testing.T) {
	dir := t.TempDir()

	// Empty dir returns nil, nil.
	card, err := LoadPreviousSlice("", "us-east-1")
	if err != nil || card != nil {
		t.Fatalf("empty dir: got (%v, %v), want (nil, nil)", card, err)
	}

	// Missing file returns nil, nil.
	card, err = LoadPreviousSlice(dir, "us-east-1")
	if err != nil || card != nil {
		t.Fatalf("missing file: got (%v, %v), want (nil, nil)", card, err)
	}

	// Existing file is loaded.
	_, raw, err := BuildRegionSlice("us-east-1", sliceData("us-east-1", 0.1, 2), sliceSpot(), sliceSpotSource, nil)
	if err != nil {
		t.Fatalf("BuildRegionSlice: %v", err)
	}
	awsDir := filepath.Join(dir, "aws")
	if err := os.MkdirAll(awsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(awsDir, "us-east-1.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadPreviousSlice(dir, "us-east-1")
	if err != nil {
		t.Fatalf("LoadPreviousSlice: %v", err)
	}
	if loaded == nil || loaded.DefaultRegion != "us-east-1" {
		t.Fatalf("loaded = %+v", loaded)
	}
}
