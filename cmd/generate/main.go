/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

// Command generate downloads upstream AWS EC2, RDS, and Spot Advisor pricing
// data, builds validated v1 per-region rate cards and manifest.json, and writes
// them atomically to --output-dir.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ardikabs/hibernator-cost-model/internal/aws"
	v1 "github.com/ardikabs/hibernator/api/costmodel/v1"
)

type config struct {
	outputDir    string
	regions      string
	concurrency  int
	previousDir  string
	version      string
	baseURL      string
	spotURL      string
	allowPartial bool
	latestFile   string
	anchorRegion string
	force        bool
}

func main() {
	var cfg config
	flag.StringVar(&cfg.outputDir, "output-dir", "dist/rates", "Directory to write manifest.json and provider rate cards")
	flag.StringVar(&cfg.regions, "regions", "all", "Comma-separated AWS regions or 'all' to discover from AWS region_index.json")
	flag.IntVar(&cfg.concurrency, "concurrency", 2, "Maximum number of regions fetched and built concurrently")
	flag.StringVar(&cfg.previousDir, "previous-dir", "", "Optional previous output directory for 90% SKU retention checks")
	flag.StringVar(&cfg.version, "version", "", "Optional release version (YYYY-MM-DD); defaults to newest upstream publication date")
	flag.StringVar(&cfg.baseURL, "base-url", aws.DefaultBaseURL, "AWS Pricing API base URL")
	flag.StringVar(&cfg.spotURL, "spot-url", aws.DefaultSpotURL, "AWS Spot Advisor JSON URL")
	flag.BoolVar(&cfg.allowPartial, "allow-partial", false, "Continue if individual regions or Spot Advisor fail")
	flag.StringVar(&cfg.latestFile, "latest-file", "", "Optional LATEST version tracking file; skips generation when anchor region and Spot Advisor are unchanged")
	flag.StringVar(&cfg.anchorRegion, "anchor-region", "", "AWS region used as the version check anchor when --latest-file is set (defaults to LATEST AnchorRegion, then us-east-1)")
	flag.BoolVar(&cfg.force, "force", false, "Force fresh generation even when --latest-file matches upstream versions")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "generate: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, stdout, stderr io.Writer) error {
	if cfg.concurrency < 1 {
		return fmt.Errorf("concurrency must be >= 1, got %d", cfg.concurrency)
	}
	if cfg.outputDir == "" {
		return errors.New("output-dir must not be empty")
	}

	fetcher := aws.NewFetcher(aws.NewHTTPClient())
	if cfg.baseURL != "" {
		fetcher.BaseURL = cfg.baseURL
	}
	if cfg.spotURL != "" {
		fetcher.SpotURL = cfg.spotURL
	}

	return runWithFetcher(ctx, cfg, fetcher, time.Now().UTC(), stdout, stderr)
}

func runWithFetcher(ctx context.Context, cfg config, fetcher aws.RateFetcher, now time.Time, stdout, stderr io.Writer) error {
	sp := newSpinner(stderr, isTerminal(stderr))
	defer sp.Stop()

	var (
		anchorRegion   string
		anchorLabel    string
		currentLatest  aws.LatestVersions
		upstreamLatest aws.LatestVersions
		hasLatest      bool
	)
	if cfg.latestFile != "" {
		var err error
		currentLatest, hasLatest, err = aws.ReadLatestFile(cfg.latestFile)
		if err != nil {
			return err
		}

		anchorRegion = resolveAnchorRegion(cfg.anchorRegion, currentLatest, hasLatest)
		if !v1.ValidRegion(anchorRegion) {
			return fmt.Errorf("invalid anchor-region %q", anchorRegion)
		}
		anchorLabel = formatAnchorLabel(anchorRegion, currentLatest, hasLatest)

		sp.SetStatus(fmt.Sprintf("Checking upstream versions (anchor=%s)...", anchorRegion))
		upstreamLatest, err = fetcher.FetchLatest(ctx, anchorRegion)
		if err != nil {
			return fmt.Errorf("check latest versions (anchor=%s): %w", anchorRegion, err)
		}

		if !cfg.force && hasLatest && currentLatest.Equal(upstreamLatest) {
			sp.Stop()
			fmt.Fprintf(stdout, "up to date (%s): %s\n", anchorLabel, upstreamLatest)
			return nil
		}
		switch {
		case cfg.force:
			sp.Printf(stdout, "forcing generation (%s): %s\n", anchorLabel, upstreamLatest)
		case !hasLatest:
			sp.Printf(stdout, "latest file %s not found; generating fresh rate cards (%s): %s\n", cfg.latestFile, anchorLabel, upstreamLatest)
		default:
			sp.Printf(stdout, "upstream changes detected (%s): %s\n", anchorLabel, strings.Join(currentLatest.Changes(upstreamLatest), ", "))
		}
	}

	sp.SetStatus("Resolving target AWS regions...")
	regions, allMode, err := resolveRegions(ctx, fetcher, cfg.regions)
	if err != nil {
		return err
	}

	awsOutDir := filepath.Join(cfg.outputDir, "aws")
	if err := os.MkdirAll(awsOutDir, 0o755); err != nil {
		return fmt.Errorf("create output directory %s: %w", awsOutDir, err)
	}

	sp.SetStatus("Fetching AWS Spot Advisor data...")
	spot, spotSource, err := fetcher.FetchSpot(ctx)
	if err != nil {
		if !cfg.allowPartial {
			return fmt.Errorf("fetch spot advisor: %w", err)
		}
		sp.Printf(stderr, "warn: spot advisor unavailable (%v); continuing without spot discounts\n", err)
		spot = nil
		spotSource = v1.SourceEntry{}
	}

	engines := aws.DefaultRDSEngines()
	workers := min(cfg.concurrency, len(regions))

	poolCtx, cancelPool := context.WithCancel(ctx)
	defer cancelPool()

	jobs := make(chan string, len(regions))
	for _, r := range regions {
		jobs <- r
	}
	close(jobs)

	sp.SetRegionTotal(len(regions))

	var (
		mu       sync.Mutex
		slices   = make(map[string]v1.RateCard, len(regions))
		firstErr error
		wg       sync.WaitGroup
	)

	recordErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancelPool()
		}
		mu.Unlock()
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for region := range jobs {
				if poolCtx.Err() != nil {
					return
				}
				sp.StartRegion(region)
				card, skipped, err := processRegion(poolCtx, fetcher, cfg, engines, spot, spotSource, awsOutDir, region, sp, stderr)
				sp.FinishRegion(region)
				if err != nil {
					if cfg.allowPartial {
						sp.Printf(stderr, "warn: skipping region %s: %v\n", region, err)
						continue
					}
					recordErr(err)
					return
				}
				if skipped {
					continue
				}
				mu.Lock()
				slices[region] = card
				mu.Unlock()
				sp.Printf(stdout, "generated aws/%s.json (version=%s)\n", region, card.Version)
			}
		}()
	}

	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(slices) == 0 {
		return errors.New("no region slices were generated")
	}

	// Silence unused-parameter note when allMode is checked inside processRegion via cfg/allMode.
	_ = allMode

	sp.SetStatus("Writing manifest.json...")
	manifest, manifestRaw, err := aws.BuildManifest(cfg.version, now, slices)
	if err != nil {
		return err
	}
	manifestPath := filepath.Join(cfg.outputDir, "manifest.json")
	if err := writeFileAtomic(manifestPath, manifestRaw, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", manifestPath, err)
	}
	if err := validateWrittenManifest(manifestPath); err != nil {
		return err
	}

	var recordedLatest aws.LatestVersions
	if cfg.latestFile != "" {
		recordedLatest = resolveRecordedLatest(upstreamLatest, currentLatest, hasLatest, anchorRegion, slices, spotSource)
		if err := os.MkdirAll(filepath.Dir(cfg.latestFile), 0o755); err != nil {
			return fmt.Errorf("create latest file directory for %s: %w", cfg.latestFile, err)
		}
		if err := writeFileAtomic(cfg.latestFile, []byte(recordedLatest.Format()), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", cfg.latestFile, err)
		}
	}

	sp.Stop()
	fmt.Fprintf(stdout, "generated manifest.json (version=%s, regions=%d)\n", manifest.Version, len(manifest.Providers["aws"].Regions))
	if cfg.latestFile != "" {
		fmt.Fprintf(stdout, "updated %s (%s): %s\n", cfg.latestFile, anchorLabel, recordedLatest)
	}
	return nil
}

func resolveAnchorRegion(configured string, current aws.LatestVersions, hasCurrent bool) string {
	if r := strings.TrimSpace(configured); r != "" {
		return r
	}
	if hasCurrent {
		if r := strings.TrimSpace(current.AnchorRegion); r != "" {
			return r
		}
	}
	return aws.DefaultAnchorRegion
}

func formatAnchorLabel(anchorRegion string, current aws.LatestVersions, hasCurrent bool) string {
	prev := strings.TrimSpace(current.AnchorRegion)
	if hasCurrent && prev != "" && prev != anchorRegion {
		return fmt.Sprintf("anchor=%s, changed from %s", anchorRegion, prev)
	}
	return fmt.Sprintf("anchor=%s", anchorRegion)
}

func resolveRecordedLatest(
	upstream aws.LatestVersions,
	current aws.LatestVersions,
	hasCurrent bool,
	anchorRegion string,
	slices map[string]v1.RateCard,
	spotSource v1.SourceEntry,
) aws.LatestVersions {
	next := upstream
	next.AnchorRegion = anchorRegion
	if card, ok := slices[anchorRegion]; ok && card.Source != nil {
		for _, e := range card.Source.Entries {
			switch e.Offer {
			case aws.OfferEC2:
				if e.Version != "" {
					next.AmazonEC2 = e.Version
				}
			case aws.OfferRDS:
				if e.Version != "" {
					next.AmazonRDS = e.Version
				}
			case aws.OfferSpot:
				if e.PublishedAt != "" {
					next.SpotAdvisor = e.PublishedAt
				}
			}
		}
	}
	if spotSource.Offer != "" && spotSource.PublishedAt != "" {
		next.SpotAdvisor = spotSource.PublishedAt
	} else if spotSource.Offer == "" {
		if hasCurrent {
			next.SpotAdvisor = current.SpotAdvisor
		} else {
			next.SpotAdvisor = ""
		}
	}
	return next
}

func processRegion(
	ctx context.Context,
	fetcher aws.RateFetcher,
	cfg config,
	engines []aws.EngineMapping,
	spot aws.SpotAdvisor,
	spotSource v1.SourceEntry,
	awsOutDir string,
	region string,
	sp *spinner,
	stderr io.Writer,
) (v1.RateCard, bool, error) {
	allMode := strings.TrimSpace(cfg.regions) == "" || strings.EqualFold(strings.TrimSpace(cfg.regions), "all")

	prev, err := aws.LoadPreviousSlice(cfg.previousDir, region)
	if err != nil {
		return v1.RateCard{}, false, fmt.Errorf("region %s: %w", region, err)
	}

	data, err := fetcher.FetchRegion(ctx, region, engines)
	if err != nil {
		if allMode && isNotFound(err) {
			sp.Printf(stderr, "warn: skipping region %s (404 from upstream)\n", region)
			return v1.RateCard{}, true, nil
		}
		return v1.RateCard{}, false, fmt.Errorf("region %s: %w", region, err)
	}

	card, raw, err := aws.BuildRegionSlice(region, data, spot, spotSource, prev)
	if err != nil {
		return v1.RateCard{}, false, err
	}

	outPath := filepath.Join(awsOutDir, region+".json")
	if err := writeFileAtomic(outPath, raw, 0o644); err != nil {
		return v1.RateCard{}, false, fmt.Errorf("write %s: %w", outPath, err)
	}
	if err := validateWrittenRateCard(outPath, region); err != nil {
		return v1.RateCard{}, false, err
	}
	return card, false, nil
}

func resolveRegions(ctx context.Context, fetcher aws.RateFetcher, spec string) ([]string, bool, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" || strings.EqualFold(trimmed, "all") {
		regions, err := fetcher.FetchRegions(ctx)
		if err != nil {
			return nil, true, err
		}
		return regions, true, nil
	}

	seen := make(map[string]struct{})
	var regions []string
	for _, part := range strings.Split(trimmed, ",") {
		r := strings.TrimSpace(part)
		if r == "" {
			continue
		}
		if !v1.ValidRegion(r) {
			return nil, false, fmt.Errorf("invalid region %q", r)
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		regions = append(regions, r)
	}
	if len(regions) == 0 {
		return nil, false, errors.New("no valid regions specified")
	}
	return regions, false, nil
}

func isNotFound(err error) bool {
	var se *aws.HTTPStatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
}

func validateWrittenRateCard(path, region string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read written rate card %s: %w", path, err)
	}
	var card v1.RateCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return fmt.Errorf("decode written rate card %s: %w", path, err)
	}
	if err := v1.ValidateRateCard(region, card); err != nil {
		return fmt.Errorf("validate written rate card %s: %w", path, err)
	}
	return nil
}

func validateWrittenManifest(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read written manifest %s: %w", path, err)
	}
	var m v1.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("decode written manifest %s: %w", path, err)
	}
	if err := v1.ValidateManifest(m); err != nil {
		return fmt.Errorf("validate written manifest %s: %w", path, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
