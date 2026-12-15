/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package aws

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	v1 "github.com/ardikabs/hibernator/api/costmodel/v1"
)

const (
	providerAWS = "aws"
	serviceEC2  = "ec2"
	serviceRDS  = "rds"

	// ratePrecision is the decimal places kept per rate; it matches the pricer's
	// own rounding so the file holds nothing the pricer would discard anyway.
	ratePrecision = 4

	// minSKURetention is the share of a region's previous SKUs a refresh must
	// keep; a bigger drop means AWS changed its file shape, not its catalog.
	minSKURetention = 0.9

	dateLayout = "2006-01-02"
)

// BuildRegionSlice assembles the single-region v1 rate card for region,
// checks SKU retention against previous (when non-nil), validates via
// v1.ValidateRateCard (including the 2 MiB size budget), and returns both the
// card and its deterministically marshaled JSON bytes.
//
// A zero spotSource means spot data was unavailable this cycle. The slice then
// ships without spot discounts rather than failing, because on-demand rates are
// the part users depend on and spot is an optional refinement.
func BuildRegionSlice(region string, data RegionData, spot SpotAdvisor, spotSource v1.SourceEntry, previous *v1.RateCard) (v1.RateCard, []byte, error) {
	if !v1.ValidRegion(region) {
		return v1.RateCard{}, nil, fmt.Errorf("invalid region %q", region)
	}
	if data.Region != region {
		return v1.RateCard{}, nil, fmt.Errorf("data is for region %q, not %q", data.Region, region)
	}

	sources := append([]v1.SourceEntry(nil), data.Sources...)
	if spotSource.Offer != "" {
		sources = append(sources, spotSource)
	} else {
		spot = nil
	}

	version, err := newestDate(sources)
	if err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}

	ec2, err := buildRegionVariants(serviceEC2, region, data.EC2)
	if err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}
	rds, err := buildRegionVariants(serviceRDS, region, data.RDS)
	if err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}
	spotDiscounts, err := buildRegionSpot(region, spot, ec2)
	if err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}

	card := v1.RateCard{
		SchemaVersion: v1.SchemaVersion,
		Provider:      providerAWS,
		Version:       version,
		Currency:      "USD",
		DefaultRegion: region,
		Services: map[string]v1.ServiceRates{
			serviceEC2: {
				VariantDimensions: []string{"os"},
				VariantDefaults:   map[string]string{"os": "linux"},
				Variants:          ec2,
				SpotDiscountPct:   spotDiscounts,
			},
			serviceRDS: {
				VariantDimensions: []string{"engine", "multiAZ"},
				VariantDefaults:   map[string]string{"engine": "mysql", "multiAZ": "false"},
				Variants:          rds,
			},
		},
		Source: &v1.RateCardSource{Entries: sortedSources(sources)},
	}

	if err := checkRetention(previous, card, minSKURetention); err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}

	if err := v1.ValidateRateCard(region, card); err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}

	raw, err := v1.MarshalJSON(card, v1.MaxSliceBytes)
	if err != nil {
		return v1.RateCard{}, nil, fmt.Errorf("build slice %s: %w", region, err)
	}
	return card, raw, nil
}

// BuildManifest aggregates validated regional slices into a v1.Manifest,
// merges and deduplicates source entries, sorts regions, validates via
// v1.ValidateManifest, and returns the manifest plus deterministic JSON bytes.
// If version is empty, the newest upstream publication date across all slices
// is used.
func BuildManifest(version string, generatedAt time.Time, slices map[string]v1.RateCard) (v1.Manifest, []byte, error) {
	if len(slices) == 0 {
		return v1.Manifest{}, nil, errors.New("build manifest: no region slices provided")
	}

	regions := make([]string, 0, len(slices))
	byRegion := make(map[string][]v1.SourceEntry, len(slices))
	for region, card := range slices {
		if !v1.ValidRegion(region) {
			return v1.Manifest{}, nil, fmt.Errorf("build manifest: invalid region %q", region)
		}
		if card.Source == nil || len(card.Source.Entries) == 0 {
			return v1.Manifest{}, nil, fmt.Errorf("build manifest: region %s has no source entries", region)
		}
		regions = append(regions, region)
		byRegion[region] = card.Source.Entries
	}
	sort.Strings(regions)

	entries, newest, err := mergeSourceEntries(byRegion)
	if err != nil {
		return v1.Manifest{}, nil, fmt.Errorf("build manifest: %w", err)
	}
	if version == "" {
		version = newest
	}

	m := v1.Manifest{
		SchemaVersion: v1.SchemaVersion,
		Version:       version,
		GeneratedAt:   generatedAt.UTC().Format(time.RFC3339),
		Providers: map[string]v1.ProviderManifest{
			providerAWS: {
				Regions: regions,
				Sources: entries,
			},
		},
	}

	if err := v1.ValidateManifest(m); err != nil {
		return v1.Manifest{}, nil, fmt.Errorf("build manifest: %w", err)
	}

	raw, err := v1.MarshalJSON(m, 0)
	if err != nil {
		return v1.Manifest{}, nil, fmt.Errorf("build manifest: %w", err)
	}
	return m, raw, nil
}

// LoadPreviousSlice loads a previously generated rate card from
// <dir>/aws/<region>.json for SKU retention checks. Returns (nil, nil) when dir
// is empty or the file does not exist (e.g., a newly added AWS region).
func LoadPreviousSlice(dir, region string) (*v1.RateCard, error) {
	if dir == "" {
		return nil, nil
	}
	if !v1.ValidRegion(region) {
		return nil, fmt.Errorf("invalid region %q", region)
	}
	path := filepath.Join(dir, providerAWS, region+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read previous slice %s: %w", path, err)
	}
	var card v1.RateCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return nil, fmt.Errorf("decode previous slice %s: %w", path, err)
	}
	return &card, nil
}

// buildRegionVariants pivots single-region [variantKey][sku] input into the
// card's [variantKey][region][sku] layout, rounding rates on the way.
func buildRegionVariants(service, region string, rates VariantRates) (map[string]map[string]map[string]float64, error) {
	out := map[string]map[string]map[string]float64{}
	kept := 0
	for key, skus := range rates {
		for sku, rate := range skus {
			rate = v1.RoundFloat(rate, ratePrecision)
			// A rate that rounds to zero would be unusable to the pricer.
			if rate <= 0 {
				continue
			}
			if out[key] == nil {
				out[key] = map[string]map[string]float64{}
			}
			if out[key][region] == nil {
				out[key][region] = map[string]float64{}
			}
			out[key][region][sku] = rate
			kept++
		}
	}
	if kept == 0 {
		return nil, fmt.Errorf("%s: no rates for region %s", service, region)
	}
	return out, nil
}

// buildRegionSpot keeps only discounts the pricer can use: this region, SKUs
// with an on-demand rate for that region and OS, and a non-zero percentage
// (0 is indistinguishable from "no discount" in the card).
func buildRegionSpot(region string, adv SpotAdvisor, ec2 map[string]map[string]map[string]float64) (map[string]map[string]map[string]float64, error) {
	var out map[string]map[string]map[string]float64
	for osName, byType := range adv[region] {
		onDemand := ec2["os="+osName][region]
		for sku, pct := range byType {
			if pct < 0 || pct > 100 {
				return nil, fmt.Errorf("spot advisor: %s/%s/%s: savings %v outside 0-100", region, osName, sku, pct)
			}
			pct = v1.RoundFloat(pct, ratePrecision)
			if pct == 0 {
				continue
			}
			if _, ok := onDemand[sku]; !ok {
				continue
			}
			if out == nil {
				out = map[string]map[string]map[string]float64{}
			}
			if out[region] == nil {
				out[region] = map[string]map[string]float64{}
			}
			if out[region][osName] == nil {
				out[region][osName] = map[string]float64{}
			}
			out[region][osName][sku] = pct
		}
	}
	return out, nil
}

// parseSourceDate extracts and validates the leading YYYY-MM-DD date from a
// source's PublishedAt value (either a bare date or an RFC3339 timestamp).
func parseSourceDate(offer, publishedAt string) (string, error) {
	if len(publishedAt) < len(dateLayout) {
		return "", fmt.Errorf("source %s: publishedAt %q is not a date", offer, publishedAt)
	}
	day := publishedAt[:len(dateLayout)]
	if _, err := time.Parse(dateLayout, day); err != nil {
		return "", fmt.Errorf("source %s: publishedAt %q is not a date: %w", offer, publishedAt, err)
	}
	return day, nil
}

// newestDate returns the latest source publication date as YYYY-MM-DD.
func newestDate(sources []v1.SourceEntry) (string, error) {
	if len(sources) == 0 {
		return "", errors.New("no sources: cannot derive card version")
	}
	newest := ""
	for _, s := range sources {
		day, err := parseSourceDate(s.Offer, s.PublishedAt)
		if err != nil {
			return "", err
		}
		if day > newest {
			newest = day
		}
	}
	return newest, nil
}

func sortedSources(in []v1.SourceEntry) []v1.SourceEntry {
	out := append([]v1.SourceEntry(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Offer != out[j].Offer {
			return out[i].Offer < out[j].Offer
		}
		return out[i].URL < out[j].URL
	})
	return out
}

// checkRetention fails when a service lost more SKUs than the allowed fraction
// versus the previous card; a partial price-list download shows up this way.
func checkRetention(prev *v1.RateCard, next v1.RateCard, minRetention float64) error {
	if prev == nil {
		return nil
	}
	for _, service := range []string{serviceEC2, serviceRDS} {
		prevSvc, ok := prev.Services[service]
		if !ok {
			continue
		}
		before := len(serviceSKUs(prevSvc))
		after := len(serviceSKUs(next.Services[service]))
		if before > 0 && float64(after) < minRetention*float64(before) {
			return fmt.Errorf("%s: SKU count fell from %d to %d, below the %.0f%% retention floor", service, before, after, minRetention*100)
		}
	}
	return nil
}

// serviceSKUs returns the set of distinct SKUs a service prices across variants.
func serviceSKUs(svc v1.ServiceRates) map[string]struct{} {
	set := map[string]struct{}{}
	for _, byRegion := range svc.Variants {
		for _, skus := range byRegion {
			for sku := range skus {
				set[sku] = struct{}{}
			}
		}
	}
	return set
}

// mergeSourceEntries unions per-region source entries. The Spot Advisor entry
// is shared by every slice but each slice records the date it saw, so
// duplicates for the same {offer, url} collapse to the newest PublishedAt.
func mergeSourceEntries(byRegion map[string][]v1.SourceEntry) ([]v1.SourceEntry, string, error) {
	regions := make([]string, 0, len(byRegion))
	for r := range byRegion {
		regions = append(regions, r)
	}
	sort.Strings(regions)

	type key struct{ offer, url string }
	byKey := map[key]v1.SourceEntry{}
	for _, r := range regions {
		for _, e := range byRegion[r] {
			if _, err := parseSourceDate(e.Offer, e.PublishedAt); err != nil {
				return nil, "", err
			}
			k := key{e.Offer, e.URL}
			if cur, ok := byKey[k]; !ok || e.PublishedAt > cur.PublishedAt {
				byKey[k] = e
			}
		}
	}
	if len(byKey) == 0 {
		return nil, "", errors.New("slices carry no source entries, cannot derive card version")
	}

	entries := make([]v1.SourceEntry, 0, len(byKey))
	newest := ""
	for _, e := range byKey {
		day, err := parseSourceDate(e.Offer, e.PublishedAt)
		if err != nil {
			return nil, "", err
		}
		entries = append(entries, e)
		if day > newest {
			newest = day
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Offer != entries[j].Offer {
			return entries[i].Offer < entries[j].Offer
		}
		return entries[i].URL < entries[j].URL
	})
	return entries, newest, nil
}
