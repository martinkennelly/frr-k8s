// SPDX-License-Identifier:Apache-2.0

package frr

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log/level"
	"github.com/metallb/frr-k8s/internal/logging"
)

type ConfigHandler interface {
	ApplyConfig(config *Config) error
}

type StatusFetcher interface {
	GetStatus() Status
}

type StatusChanged func()

type Status struct {
	updateTime         string
	Current            string
	LastReloadResult   string
	LastReloadRevision string
}

type FRR struct {
	reloadConfig     chan reloadEvent
	Status           Status
	onStatusChanged  StatusChanged
	fallbackRouterID string
	sync.Mutex
}

const ReloadSuccess = "success"

// Create a variable for os.Hostname() in order to make it easy to mock out
// in unit tests.
var osHostname = os.Hostname

func (f *FRR) ApplyConfig(config *Config) error {
	hostname, err := osHostname()
	if err != nil {
		return err
	}

	// TODO add internal wrapper
	config.Hostname = hostname
	if f.fallbackRouterID != "" {
		for _, r := range config.Routers {
			if r.RouterID == "" {
				r.RouterID = f.fallbackRouterID
			}
		}
	}
	f.reloadConfig <- reloadEvent{config: config}
	return nil
}

var netInterfaceAddrs = net.InterfaceAddrs

func hasIPv4Address() bool {
	addrs, err := netInterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil &&
			!ipnet.IP.IsLoopback() && !ipnet.IP.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

func hashRouterID() (string, error) {
	hostname, err := osHostname()
	if err != nil {
		return "", err
	}
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, crc32.ChecksumIEEE([]byte(hostname)))
	return net.IP(b).String(), nil
}

var failureTimeout = time.Second * 5

var pollStatusInterval = 30 * time.Second

func NewFRR(ctx context.Context, onStatusChanged StatusChanged, debounceTimeout time.Duration) (*FRR, error) {
	l := logging.GetLogger()
	res := &FRR{
		reloadConfig:    make(chan reloadEvent),
		onStatusChanged: onStatusChanged,
	}

	// On IPv6-only nodes, FRR defaults router-id to 0.0.0.0 (RFC 6286 violation).
	if !hasIPv4Address() {
		routerID, err := hashRouterID()
		if err != nil {
			return nil, fmt.Errorf("failed to generate fallback router-id: %w", err)
		}
		res.fallbackRouterID = routerID
		level.Info(l).Log("op", "startup", "msg", "no IPv4 address found, using fallback router-id", "routerID", res.fallbackRouterID)
	}

	debouncer(ctx, generateAndReloadConfigFile, res.reloadConfig, debounceTimeout, failureTimeout)
	res.pollStatus(ctx)
	return res, nil
}

func (f *FRR) GetStatus() Status {
	f.Lock()
	defer f.Unlock()
	return f.Status
}

func (f *FRR) pollStatus(ctx context.Context) {
	ticker := time.NewTicker(pollStatusInterval)
	go func() {
		for {
			select {
			case <-ticker.C:
				f.pollStatusOnce()
			case <-ctx.Done():
				return
			}
		}
	}()
}

// pollStatusOnce fetches the reloader status and publishes it when the
// status timestamp changes. An unchanged timestamp means the reloader has
// not completed a new attempt, so the previous result is left untouched:
// a reloader that dies mid-apply therefore leaves the prior success
// published and does not trigger a retry.
func (f *FRR) pollStatusOnce() {
	l := logging.GetLogger()
	status, err := fetchStatus()
	if err != nil {
		// This doesn't mean the reload failed, but
		// that we were not able to fetch the status
		level.Error(l).Log("op", "fetch status", "error", err)
		return
	}
	if status.updateTime == f.Status.updateTime {
		return
	}
	if status.LastReloadResult != ReloadSuccess {
		level.Error(l).Log("op", "fetch status", "lastReloadResult", "failed")
		f.reloadConfig <- reloadEvent{useOld: true}
	}
	f.Lock()
	f.Status = status
	f.Unlock()
	if f.onStatusChanged != nil {
		f.onStatusChanged()
	}
}

var (
	statusFileName    = "/etc/frr_reloader/.status"
	runningConfig     = "/etc/frr_reloader/running-config"
	lastAppliedResult = "/etc/frr_reloader/last-error"
)

func fetchStatus() (Status, error) {
	timeStamp, status, revision, err := readLastReloadResult()
	if err != nil {
		return Status{}, fmt.Errorf("failed to read status file: %w", err)
	}

	res := Status{
		updateTime:         timeStamp,
		LastReloadRevision: revision,
	}

	bytes, err := os.ReadFile(lastAppliedResult)
	if err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("failed to read last error file: %w", err)
	}
	res.LastReloadResult = string(bytes)
	if !strings.Contains(status, "failure") {
		res.LastReloadResult = ReloadSuccess
	}

	bytes, err = os.ReadFile(runningConfig)
	if err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("failed to read running config file: %w", err)
	}
	res.Current = string(bytes)

	return res, nil
}

func readLastReloadResult() (string, string, string, error) {
	data, err := os.ReadFile(statusFileName)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to read status file: %w", err)
	}

	fields := strings.Fields(string(data))
	switch len(fields) {
	case 2:
		return fields[0], fields[1], "", nil
	case 3:
		return fields[0], fields[1], fields[2], nil
	default:
		return "", "", "", fmt.Errorf("invalid FRR reload status format")
	}
}
