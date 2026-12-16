/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package aws

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// DefaultAnchorRegion is the AWS region inspected when checking whether
// upstream EC2 and RDS price lists have changed since the last build.
const DefaultAnchorRegion = "us-east-1"

// KeyAnchorRegion is the key name used in LATEST to record the anchor region
// that the tracked offer versions were fetched from.
const KeyAnchorRegion = "AnchorRegion"

// LatestVersions tracks the upstream source versions recorded for the most
// recent rate-card build (as stored in the repository's LATEST file).
// AnchorRegion is informational reference metadata identifying the AWS region
// the EC2 and RDS versions came from; it does not participate in version
// equality or change detection.
type LatestVersions struct {
	AnchorRegion string
	AmazonEC2    string
	AmazonRDS    string
	SpotAdvisor  string
}

// Equal reports whether v and other have identical versions for every tracked
// offer source. AnchorRegion is informational only and is intentionally ignored.
func (v LatestVersions) Equal(other LatestVersions) bool {
	return v.AmazonEC2 == other.AmazonEC2 &&
		v.AmazonRDS == other.AmazonRDS &&
		v.SpotAdvisor == other.SpotAdvisor
}

// Changes describes each source whose version differs between v (previous) and
// next (upstream), in canonical order.
func (v LatestVersions) Changes(next LatestVersions) []string {
	var diffs []string
	if v.AmazonEC2 != next.AmazonEC2 {
		diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", OfferEC2, displayVersion(v.AmazonEC2), displayVersion(next.AmazonEC2)))
	}
	if v.AmazonRDS != next.AmazonRDS {
		diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", OfferRDS, displayVersion(v.AmazonRDS), displayVersion(next.AmazonRDS)))
	}
	if v.SpotAdvisor != next.SpotAdvisor {
		diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", OfferSpot, displayVersion(v.SpotAdvisor), displayVersion(next.SpotAdvisor)))
	}
	return diffs
}

// Format serializes v into the canonical KEY=VALUE representation written to LATEST.
func (v LatestVersions) Format() string {
	var b strings.Builder
	if v.AnchorRegion != "" {
		fmt.Fprintf(&b, "%s=%s\n", KeyAnchorRegion, v.AnchorRegion)
	}
	fmt.Fprintf(&b, "%s=%s\n", OfferEC2, v.AmazonEC2)
	fmt.Fprintf(&b, "%s=%s\n", OfferRDS, v.AmazonRDS)
	fmt.Fprintf(&b, "%s=%s\n", OfferSpot, v.SpotAdvisor)
	return b.String()
}

// String returns a concise single-line summary of the tracked versions.
func (v LatestVersions) String() string {
	return fmt.Sprintf("%s=%s %s=%s %s=%s",
		OfferEC2, displayVersion(v.AmazonEC2),
		OfferRDS, displayVersion(v.AmazonRDS),
		OfferSpot, displayVersion(v.SpotAdvisor),
	)
}

func displayVersion(s string) string {
	if s == "" {
		return "<none>"
	}
	return s
}

// ParseLatest parses KEY=VALUE lines from a LATEST file. Blank lines and
// lines starting with '#' are ignored; unknown keys are ignored so the file
// stays forward-compatible if additional offers are tracked later.
func ParseLatest(r io.Reader) (LatestVersions, error) {
	var out LatestVersions
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return LatestVersions{}, fmt.Errorf("line %d: expected KEY=VALUE, got %q", lineNo, line)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			return LatestVersions{}, fmt.Errorf("line %d: empty key in %q", lineNo, line)
		}
		switch key {
		case KeyAnchorRegion:
			out.AnchorRegion = val
		case OfferEC2:
			out.AmazonEC2 = val
		case OfferRDS:
			out.AmazonRDS = val
		case OfferSpot:
			out.SpotAdvisor = val
		}
	}
	if err := scanner.Err(); err != nil {
		return LatestVersions{}, err
	}
	return out, nil
}

// ReadLatestFile reads and parses a LATEST file from path. If the file does
// not exist, it returns (LatestVersions{}, false, nil) so callers treat the
// first run as needing a fresh build.
func ReadLatestFile(path string) (LatestVersions, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return LatestVersions{}, false, nil
		}
		return LatestVersions{}, false, fmt.Errorf("read latest file %s: %w", path, err)
	}
	defer f.Close()

	v, err := ParseLatest(f)
	if err != nil {
		return LatestVersions{}, false, fmt.Errorf("parse latest file %s: %w", path, err)
	}
	return v, true, nil
}
