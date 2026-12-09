/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2026 Hygon Information Technology Co., Ltd.
 */

package main

import (
	"errors"
	"flag"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	// glog writes to files under the temp dir unless told otherwise.
	_ = flag.Set("logtostderr", "true")
	os.Exit(m.Run())
}

// driverWaitPlan decides the delay before the next driver check. The schedule
// is: every 10s for the first 2 minutes, every minute until 10 minutes, then
// every 5 minutes.
func TestDriverWaitPlan(t *testing.T) {
	tests := []struct {
		name      string
		elapsed   time.Duration
		want      time.Duration
		wantLevel int
	}{
		{"just started", 0, 10 * time.Second, 0},
		{"negative elapsed", -time.Second, 10 * time.Second, 0},
		{"just before 2 minutes", 2*time.Minute - time.Nanosecond, 10 * time.Second, 0},
		{"at 2 minutes", 2 * time.Minute, time.Minute, 1},
		{"just before 10 minutes", 10*time.Minute - time.Nanosecond, time.Minute, 1},
		{"at 10 minutes", 10 * time.Minute, 5 * time.Minute, 2},
		{"two days", 48 * time.Hour, 5 * time.Minute, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, level := driverWaitPlan(tt.elapsed)
			if got != tt.want {
				t.Errorf("driverWaitPlan(%s) interval = %s, want %s", tt.elapsed, got, tt.want)
			}
			if level != tt.wantLevel {
				t.Errorf("driverWaitPlan(%s) level = %d, want %d", tt.elapsed, level, tt.wantLevel)
			}
		})
	}
}

func TestWaitForDriverReturnsImmediately(t *testing.T) {
	sleeps := 0
	waitForDriver(
		func() bool { return true },
		func(time.Duration) { sleeps++ },
		time.Now,
	)
	if sleeps != 0 {
		t.Errorf("sleep called %d times, want 0", sleeps)
	}
}

// waitForDriver must keep polling until the driver shows up and follow the
// backoff schedule while it does.
func TestWaitForDriverBacksOff(t *testing.T) {
	now := time.Unix(0, 0)
	var sleeps []time.Duration

	checkCalls := 0
	check := func() bool {
		checkCalls++
		return checkCalls > 13 // fail 13 times, then the driver appears
	}
	sleep := func(d time.Duration) {
		sleeps = append(sleeps, d)
		now = now.Add(d)
	}

	waitForDriver(check, sleep, func() time.Time { return now })

	want := make([]time.Duration, 0, 13)
	for i := 0; i < 12; i++ {
		want = append(want, 10*time.Second)
	}
	want = append(want, time.Minute) // 13th check happens at the 2 minute mark

	if !reflect.DeepEqual(sleeps, want) {
		t.Errorf("sleep sequence = %v, want %v", sleeps, want)
	}
}

// A long wait must settle at the 5 minute cap and never exceed it.
func TestWaitForDriverReachesMaxInterval(t *testing.T) {
	now := time.Unix(0, 0)
	var sleeps []time.Duration

	checkCalls := 0
	check := func() bool {
		checkCalls++
		return checkCalls > 21
	}
	sleep := func(d time.Duration) {
		sleeps = append(sleeps, d)
		now = now.Add(d)
	}

	waitForDriver(check, sleep, func() time.Time { return now })

	if len(sleeps) != 21 {
		t.Fatalf("sleep count = %d, want 21", len(sleeps))
	}
	if got := sleeps[len(sleeps)-1]; got != 5*time.Minute {
		t.Errorf("last sleep = %s, want %s", got, 5*time.Minute)
	}
	for i, d := range sleeps {
		if d > 5*time.Minute {
			t.Errorf("sleep[%d] = %s exceeds the %s cap", i, d, 5*time.Minute)
		}
	}
}

func TestInitDCGMReturnsAfterFirstSuccess(t *testing.T) {
	shutdowns := 0
	sleeps := 0

	initDCGM(
		func() error { return nil },
		func() error { shutdowns++; return nil },
		func(time.Duration) { sleeps++ },
	)

	if shutdowns != 0 || sleeps != 0 {
		t.Errorf("shutdowns = %d, sleeps = %d, want 0 and 0", shutdowns, sleeps)
	}
}

func TestInitDCGMRetriesUntilSuccess(t *testing.T) {
	attempts := 0
	shutdowns := 0
	var sleeps []time.Duration

	initFn := func() error {
		attempts++
		if attempts < 3 {
			return errors.New("dcgm init failed")
		}
		return nil
	}
	shutdownFn := func() error { shutdowns++; return nil }
	sleep := func(d time.Duration) { sleeps = append(sleeps, d) }

	initDCGM(initFn, shutdownFn, sleep)

	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
	if shutdowns != 2 {
		t.Errorf("shutdowns = %d, want 2 (one after each failed attempt)", shutdowns)
	}
	if len(sleeps) != 2 {
		t.Fatalf("sleeps = %d, want 2", len(sleeps))
	}
	for i, d := range sleeps {
		if d != dcgmRetryInterval {
			t.Errorf("sleep[%d] = %s, want %s", i, d, dcgmRetryInterval)
		}
	}
}

// The running component probes the driver periodically. A loss must be
// reported once, repeated failures must stay quiet, and the first successful
// probe after a loss must report recovery exactly once.
func TestDriverMonitorTransitions(t *testing.T) {
	steps := []struct {
		name string
		up   bool
		want driverTransition
	}{
		{"driver still up", true, driverUnchanged},
		{"driver lost", false, driverLost},
		{"driver still down", false, driverUnchanged},
		{"driver still down", false, driverUnchanged},
		{"driver back", true, driverRecovered},
		{"driver still up", true, driverUnchanged},
		{"driver lost again", false, driverLost},
		{"driver back again", true, driverRecovered},
	}

	m := &driverMonitor{ready: true}
	for _, step := range steps {
		if got := m.observe(step.up); got != step.want {
			t.Errorf("%s: observe(%v) = %v, want %v", step.name, step.up, got, step.want)
		}
	}
}
