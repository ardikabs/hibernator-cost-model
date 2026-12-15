/*
Copyright 2026 Ardika Saputro.
Licensed under the Apache License, Version 2.0.
*/

package main

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSpinner_DisabledDoesNotEmitANSI(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sp := newSpinner(&stderr, false)
	defer sp.Stop()

	sp.SetStatus("Fetching Spot Advisor...")
	sp.SetRegionTotal(2)
	sp.StartRegion("ap-southeast-3")
	sp.FinishRegion("ap-southeast-3")
	sp.Printf(&stdout, "generated aws/ap-southeast-3.json\n")
	sp.Stop()

	if stderr.Len() != 0 {
		t.Errorf("disabled spinner wrote to stderr: %q", stderr.String())
	}
	if got := stdout.String(); got != "generated aws/ap-southeast-3.json\n" {
		t.Errorf("stdout = %q", got)
	}
}

func TestSpinner_EnabledDrawsClearsAndIsRaceFree(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sp := newSpinnerWithInterval(&stderr, true, 5*time.Millisecond)

	sp.SetStatus("Discovering AWS regions...")
	sp.SetRegionTotal(2)

	var wg sync.WaitGroup
	for _, r := range []string{"ap-southeast-3", "eu-west-1"} {
		wg.Add(1)
		go func(region string) {
			defer wg.Done()
			sp.StartRegion(region)
			time.Sleep(15 * time.Millisecond)
			sp.FinishRegion(region)
			sp.Printf(&stdout, "generated aws/%s.json\n", region)
		}(r)
	}
	wg.Wait()
	sp.Stop()
	// Calling Stop a second time must be a safe no-op.
	sp.Stop()

	out := stderr.String()
	if !strings.Contains(out, "Discovering AWS regions...") {
		t.Errorf("stderr missing status: %q", out)
	}
	if !strings.Contains(out, "Generating rate cards") {
		t.Errorf("stderr missing region progress: %q", out)
	}
	if !strings.HasSuffix(out, clearLineSeq) {
		t.Errorf("stderr should end by clearing the spinner line, got tail %q", out[max(0, len(out)-16):])
	}
	if !strings.Contains(stdout.String(), "generated aws/ap-southeast-3.json") ||
		!strings.Contains(stdout.String(), "generated aws/eu-west-1.json") {
		t.Errorf("stdout missing generated lines: %q", stdout.String())
	}
}
