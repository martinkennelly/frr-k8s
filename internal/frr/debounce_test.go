// SPDX-License-Identifier:Apache-2.0

package frr

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

const timer = 10 * time.Millisecond
const failureTimer = 10 * time.Millisecond

func TestDebounce(t *testing.T) {
	result := make(chan *Config, 10) // buffered to accommodate spurious rewrites
	dummyUpdate := func(config *Config) error {
		result <- config
		return nil
	}

	reload := make(chan reloadEvent)
	defer close(reload)
	debouncer(context.Background(), dummyUpdate, reload, timer, failureTimer)
	reload <- reloadEvent{config: &Config{Hostname: "1"}}
	reload <- reloadEvent{config: &Config{Hostname: "2"}}
	reload <- reloadEvent{config: &Config{Hostname: "3"}}
	if len(result) != 0 {
		t.Fatal("received update before time")
	}
	time.Sleep(3 * timer)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	updated := <-result
	if updated.Hostname != "3" {
		t.Fatal("Config was not updated")
	}

	reload <- reloadEvent{config: &Config{Hostname: "3"}}
	reload <- reloadEvent{config: &Config{Hostname: "4"}}
	reload <- reloadEvent{config: &Config{Hostname: "5"}}
	time.Sleep(3 * timer)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	updated = <-result
	if updated.Hostname != "5" {
		t.Fatal("Config was not updated")
	}
}

func TestDebounceWaitsForQuietPeriod(t *testing.T) {
	result := make(chan *Config, 10)
	dummyUpdate := func(config *Config) error {
		result <- config
		return nil
	}

	reload := make(chan reloadEvent)
	defer close(reload)
	quietPeriod := 100 * time.Millisecond
	debouncer(context.Background(), dummyUpdate, reload, quietPeriod, failureTimer)

	reload <- reloadEvent{config: &Config{Hostname: "1"}}
	time.Sleep(quietPeriod / 2)
	reload <- reloadEvent{config: &Config{Hostname: "2"}}
	time.Sleep(quietPeriod * 3 / 4)
	if len(result) != 0 {
		t.Fatal("received update before the quiet period elapsed")
	}

	time.Sleep(quietPeriod)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	if updated := <-result; updated.Hostname != "2" {
		t.Fatal("Config was not updated to the latest value")
	}
}

func TestDebounceRetry(t *testing.T) {
	result := make(chan *Config, 10) // buffered to accommodate spurious rewrites
	count := 0
	dummyUpdate := func(config *Config) error {
		count++
		if count <= 3 {
			return fmt.Errorf("error")
		}
		result <- config
		return nil
	}

	reload := make(chan reloadEvent)
	defer close(reload)
	debouncer(context.Background(), dummyUpdate, reload, timer, failureTimer)

	reload <- reloadEvent{config: &Config{Hostname: "1"}}
	reload <- reloadEvent{config: &Config{Hostname: "2"}}
	if len(result) != 0 {
		t.Fatal("received update before time")
	}
	time.Sleep(10 * failureTimer)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	updated := <-result
	if updated.Hostname != "2" {
		t.Fatal("Config was not updated")
	}
}

func TestDebounceReuseOld(t *testing.T) {
	result := make(chan *Config, 10) // buffered to accommodate spurious rewrites
	dummyUpdate := func(config *Config) error {
		result <- config
		return nil
	}

	reload := make(chan reloadEvent)
	defer close(reload)
	debouncer(context.Background(), dummyUpdate, reload, timer, failureTimer)

	reload <- reloadEvent{config: &Config{Hostname: "1"}}
	if len(result) != 0 {
		t.Fatal("received update before time")
	}
	time.Sleep(3 * timer)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	updated := <-result
	if updated.Hostname != "1" {
		t.Fatal("Config was not updated")
	}
	// reload to see if the debouncer uses the old config
	reload <- reloadEvent{useOld: true}
	time.Sleep(3 * timer)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	updated = <-result
	if updated.Hostname != "1" {
		t.Fatal("Config was not updated")
	}
}

func TestDebounceSameConfig(t *testing.T) {
	result := make(chan *Config, 10) // buffered to accommodate spurious rewrites
	dummyUpdate := func(config *Config) error {
		result <- config
		return nil
	}

	reload := make(chan reloadEvent)
	defer close(reload)
	debouncer(context.Background(), dummyUpdate, reload, timer, failureTimer)
	reload <- reloadEvent{config: &Config{Hostname: "1"}}
	reload <- reloadEvent{config: &Config{Hostname: "2"}}
	reload <- reloadEvent{config: &Config{Hostname: "3", Routers: []*RouterConfig{{MyASN: 23}}}}
	if len(result) != 0 {
		t.Fatal("received update before time")
	}
	time.Sleep(3 * timer)
	if len(result) != 1 {
		t.Fatal("received extra updates", len(result))
	}
	updated := <-result
	if updated.Hostname != "3" {
		t.Fatal("Config was not updated")
	}

	reload <- reloadEvent{config: &Config{Hostname: "3", Routers: []*RouterConfig{{MyASN: 23}}}}
	reload <- reloadEvent{config: &Config{Hostname: "3", Routers: []*RouterConfig{{MyASN: 23}}}}

	time.Sleep(3 * timer)
	if len(result) != 0 {
		updated := <-result
		t.Fatalf("received extra updates: %d %s", len(result), updated.Hostname)
	}
}

func TestDebounceBoundsSustainedUpdates(t *testing.T) {
	const quiet = time.Second
	const retry = 2 * quiet
	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("failFirst=%t", failFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reload := make(chan reloadEvent)
				defer close(reload)
				result := make(chan string, 16)
				calls := 0
				debouncer(t.Context(), func(config *Config) error {
					result <- config.InputRevision
					calls++
					if failFirst && calls == 1 {
						return fmt.Errorf("reload failed")
					}
					return nil
				}, reload, quiet, retry)

				send := func(revision int) {
					reload <- reloadEvent{config: &Config{InputRevision: fmt.Sprint(revision)}}
					synctest.Wait()
				}
				expect := func(revision int) {
					t.Helper()
					synctest.Wait()
					select {
					case received := <-result:
						if received != fmt.Sprint(revision) {
							t.Fatalf("dispatched revision %s, want %d", received, revision)
						}
					default:
						t.Fatalf("revision %d was not dispatched", revision)
					}
				}
				expectNone := func() {
					t.Helper()
					synctest.Wait()
					select {
					case received := <-result:
						t.Fatalf("unexpected dispatch of revision %s", received)
					default:
					}
				}

				// Send at half-intervals up to the cap, and check before
				// sending the update that lands exactly on the deadline.
				for revision := range 8 {
					send(revision)
					expectNone()
					time.Sleep(quiet / 2)
				}
				expect(7)

				last := 9
				if failFirst {
					for revision := 8; revision < 12; revision++ {
						send(revision)
						expectNone()
						time.Sleep(quiet / 2)
					}
					expect(11)
					last = 13
				}
				send(last - 1)
				time.Sleep(quiet / 2)
				send(last)
				time.Sleep(quiet / 2)
				expectNone()
				time.Sleep(quiet / 2)
				expect(last)
				time.Sleep(2 * quiet)
				expectNone()
			})
		})
	}
}
