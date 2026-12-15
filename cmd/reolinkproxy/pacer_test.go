package main

import (
	"math"
	"testing"
	"time"
)

func TestNTPFromMicros(t *testing.T) {
	t.Parallel()

	now := time.Now()
	us := uint64(now.UnixMicro())
	got := ntpFromMicros(us)
	if got.UnixMicro() != now.UnixMicro() {
		t.Fatalf("ntpFromMicros(%d) = %v, want %v", us, got, now)
	}

	if !ntpFromMicros(0).IsZero() {
		t.Fatal("zero micros must map to zero time (no NTP)")
	}
	if !ntpFromMicros(math.MaxInt64 + 1).IsZero() {
		t.Fatal("overflowing micros must map to zero time")
	}
}

// Video and audio share one timestampUnwrapper per stream, so NTP values
// derived from the same camera timestamp must agree across both paths.
func TestNTPSharedClockAgreement(t *testing.T) {
	t.Parallel()

	var unwrapper timestampUnwrapper
	unwrapper.nowUnixMicro = func() int64 { return 1_000_000_000 }

	videoUS := unwrapper.unwrap(5_000_000)
	audioUS := unwrapper.unwrap(5_000_000)
	if ntpFromMicros(videoUS) != ntpFromMicros(audioUS) {
		t.Fatalf("video ntp %v != audio ntp %v for the same camera timestamp", ntpFromMicros(videoUS), ntpFromMicros(audioUS))
	}
}

// A source whose clock runs fast (frames arrive faster than their nominal
// duration, e.g. a doorbell's audio ADC) must not build an ever-growing
// backlog in the pacer queue: latency has to stay bounded by maxLead (#30).
func TestMediaPacerBoundsBacklogFromFastSource(t *testing.T) {
	t.Parallel()

	const (
		frameDur = 10 * time.Millisecond
		arrival  = 8 * time.Millisecond // source 25% faster than nominal
		frames   = 200                  // 1.6s of arrivals
		maxLead  = 60 * time.Millisecond
	)
	p := &mediaPacer{
		ch:             make(chan pacedFrame, 1000),
		maxLead:        maxLead,
		initialLatency: 20 * time.Millisecond,
		snapOnPast:     true,
	}
	go p.run(t.Context())

	tick := time.NewTicker(arrival)
	defer tick.Stop()
	for range frames {
		<-tick.C
		p.enqueue(pacedFrame{duration: frameDur})
	}

	// Unbounded, the backlog is ~40 frames (400ms) here and keeps growing;
	// bounded, it holds at most ~maxLead of arrivals.
	if backlog := len(p.ch); backlog > 20 {
		t.Fatalf("pacer backlog = %d frames (%v) after %v of a fast source; want bounded by maxLead %v",
			backlog, time.Duration(backlog)*frameDur, time.Duration(frames)*arrival, maxLead)
	}
}

// With snapOnPast (audio), a delivery stall followed by a catch-up burst used
// to leave the burst queued for good: the source rate equals the pacing rate,
// so the backlog never drained and every longer stall ratcheted latency up,
// while video (no snap) burst-drained back to live (#30).
func TestMediaPacerDrainsBacklogAfterStall(t *testing.T) {
	t.Parallel()

	const (
		frameDur = 10 * time.Millisecond
		stall    = 300 * time.Millisecond
	)
	p := &mediaPacer{
		ch:             make(chan pacedFrame, 1000),
		maxLead:        60 * time.Millisecond,
		initialLatency: 20 * time.Millisecond,
		snapOnPast:     true,
	}
	go p.run(t.Context())

	steady := func(n int) {
		tick := time.NewTicker(frameDur)
		defer tick.Stop()
		for range n {
			<-tick.C
			p.enqueue(pacedFrame{duration: frameDur})
		}
	}
	steady(20)
	time.Sleep(stall)
	for range int(stall / frameDur) { // the stalled frames arrive at once
		p.enqueue(pacedFrame{duration: frameDur})
	}
	steady(60)

	if backlog := len(p.ch); backlog > 12 {
		t.Fatalf("pacer backlog = %d frames (%v) 600ms after a %v stall; want drained to about maxLead",
			backlog, time.Duration(backlog)*frameDur, stall)
	}
}
