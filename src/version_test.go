package main

import (
	"strings"
	"testing"
	"time"
)

func TestVersionRuleYearMonthDayHourMinuteSecond(t *testing.T) {
	original := appVersion
	defer func() { appVersion = original }()
	appVersion = "20260812153045"
	if got := normalizedAppVersion(); got != appVersion {
		t.Fatalf("normalized version=%q", got)
	}
	if got := appVersionLabel(); !strings.Contains(got, appVersion) {
		t.Fatalf("version label=%q", got)
	}
	appVersion = "2026-08-12"
	if got := normalizedAppVersion(); got != "00000000000000" {
		t.Fatalf("invalid version normalized=%q", got)
	}
}

func TestDownloadSpeedTracker(t *testing.T) {
	start := time.Date(2026, 8, 12, 10, 0, 0, 0, time.Local)
	tracker := newDownloadSpeedTracker(start)
	if got := tracker.Update(start.Add(500*time.Millisecond), 1024); got != "实时 2.0 KB/s" {
		t.Fatalf("realtime speed=%q", got)
	}
	if got := tracker.Update(start.Add(time.Second), 2048); got != "实时 2.0 KB/s" {
		t.Fatalf("second realtime speed=%q", got)
	}
	if got := tracker.Update(start.Add(1500*time.Millisecond), 2048); got != "实时 0 B/s" {
		t.Fatalf("stalled realtime speed=%q", got)
	}
	if got := tracker.Average(start.Add(2 * time.Second)); got != "平均 1.0 KB/s" {
		t.Fatalf("average speed=%q", got)
	}
}

func TestDownloadSpeedIgnoresOutOfOrderByteCounts(t *testing.T) {
	start := time.Unix(1000, 0)
	tracker := newDownloadSpeedTracker(start)
	tracker.Update(start.Add(500*time.Millisecond), 1024)
	// Both events arrive before the next sample. The lower cumulative count
	// can arrive later even though the byte counter itself never decreased.
	tracker.Update(start.Add(600*time.Millisecond), 3072)
	tracker.Update(start.Add(700*time.Millisecond), 2048)
	if got := tracker.Average(start.Add(time.Second)); got != "平均 3.0 KB/s" {
		t.Errorf("late callback lowered the recorded total: average=%q", got)
	}
	if got := tracker.Tick(start.Add(time.Second)); got != "实时 4.0 KB/s" {
		t.Errorf("ticker did not use the latest byte count: speed=%q", got)
	}
	if got := tracker.Tick(start.Add(1500 * time.Millisecond)); got != "实时 0 B/s" {
		t.Errorf("ticker did not show the idle rate: speed=%q", got)
	}
}
