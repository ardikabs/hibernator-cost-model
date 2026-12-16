/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package aws

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseLatest_RoundTripAndComments(t *testing.T) {
	input := `
# comment line
AnchorRegion = ap-southeast-3
AmazonEC2=20261214215958
AmazonRDS = 20261214210433
SpotAdvisor=2026-03-20
UnknownOffer=ignored
`
	got, err := ParseLatest(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseLatest: %v", err)
	}
	want := LatestVersions{
		AnchorRegion: "ap-southeast-3",
		AmazonEC2:    "20261214215958",
		AmazonRDS:    "20261214210433",
		SpotAdvisor:  "2026-03-20",
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	formatted := got.Format()
	wantFmt := "AnchorRegion=ap-southeast-3\nAmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n"
	if formatted != wantFmt {
		t.Errorf("Format() = %q, want %q", formatted, wantFmt)
	}

	reparsed, err := ParseLatest(strings.NewReader(formatted))
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if reparsed != want {
		t.Errorf("reparsed = %+v, want %+v", reparsed, want)
	}
}

func TestLatestVersions_FormatOmitsEmptyAnchorRegion(t *testing.T) {
	v := LatestVersions{
		AmazonEC2:   "20261214215958",
		AmazonRDS:   "20261214210433",
		SpotAdvisor: "2026-03-20",
	}
	want := "AmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20\n"
	if got := v.Format(); got != want {
		t.Errorf("Format() = %q, want %q", got, want)
	}
}

func TestParseLatest_ErrorsOnMalformedLine(t *testing.T) {
	for name, input := range map[string]string{
		"missing equals": "AmazonEC2 20261214215958\n",
		"empty key":      "=20261214215958\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseLatest(strings.NewReader(input)); err == nil {
				t.Fatalf("%s: expected error", name)
			}
		})
	}
}

func TestReadLatestFile_MissingReturnsFalse(t *testing.T) {
	got, exists, err := ReadLatestFile(filepath.Join(t.TempDir(), "LATEST"))
	if err != nil {
		t.Fatalf("ReadLatestFile: %v", err)
	}
	if exists {
		t.Fatal("exists = true for missing file, want false")
	}
	if got != (LatestVersions{}) {
		t.Errorf("got %+v, want zero LatestVersions", got)
	}
}

func TestReadLatestFile_ExistingWithoutTrailingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "LATEST")
	raw := "AmazonEC2=20261214215958\nAmazonRDS=20261214210433\nSpotAdvisor=2026-03-20"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	got, exists, err := ReadLatestFile(path)
	if err != nil {
		t.Fatalf("ReadLatestFile: %v", err)
	}
	if !exists {
		t.Fatal("exists = false, want true")
	}
	want := LatestVersions{
		AmazonEC2:   "20261214215958",
		AmazonRDS:   "20261214210433",
		SpotAdvisor: "2026-03-20",
	}
	if !got.Equal(want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestLatestVersions_Changes(t *testing.T) {
	prev := LatestVersions{
		AnchorRegion: "ap-southeast-3",
		AmazonEC2:    "20261214215958",
		AmazonRDS:    "20261214210433",
		SpotAdvisor:  "2026-03-20",
	}
	next := LatestVersions{
		AnchorRegion: "us-east-1",
		AmazonEC2:    "20261220000000",
		AmazonRDS:    "20261214210433",
		SpotAdvisor:  "2026-04-01",
	}
	got := prev.Changes(next)
	want := []string{
		"AmazonEC2: 20261214215958 -> 20261220000000",
		"SpotAdvisor: 2026-03-20 -> 2026-04-01",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Changes = %v, want %v", got, want)
	}
}

func TestLatestVersions_EqualIgnoresAnchorRegion(t *testing.T) {
	a := LatestVersions{
		AnchorRegion: "ap-southeast-3",
		AmazonEC2:    "20261214215958",
		AmazonRDS:    "20261214210433",
		SpotAdvisor:  "2026-03-20",
	}
	b := LatestVersions{
		AnchorRegion: "us-east-1",
		AmazonEC2:    "20261214215958",
		AmazonRDS:    "20261214210433",
		SpotAdvisor:  "2026-03-20",
	}
	if !a.Equal(b) {
		t.Errorf("Equal(%+v, %+v) = false, want true (AnchorRegion is informational)", a, b)
	}
	if diffs := a.Changes(b); len(diffs) != 0 {
		t.Errorf("Changes(%+v, %+v) = %v, want empty", a, b, diffs)
	}
}
