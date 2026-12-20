package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/upwatchly/metrics-agent/internal/client"
	"github.com/upwatchly/metrics-agent/internal/collector"
)

const (
	defaultReportInterval = 60 // seconds

	minReportInterval = 10 * time.Second
	maxReportInterval = 3600 * time.Second
)

// Agent orchestrates metric collection and reporting.
type Agent struct {
	client    *client.Client
	collector *collector.Collector
	version   string

	// Mutable state protected by mu
	mu             sync.RWMutex
	reportInterval time.Duration
	serverID       string
	organizationID string

	// Latest collected metrics snapshot
	latestMetrics *client.MetricsReport
	metricsMu     sync.RWMutex

	// Signal channels
	firstReady chan struct{} // closed when first metrics collected
}

// New creates a new Agent. `version` is stamped into every report so the server
// can track which agent build each host is running.
func New(cfg *Config, version string) *Agent {
	return &Agent{
		client:  client.New(cfg.APIEndpoint, cfg.APIKey, cfg.DisableKeepAlive),
		version: version,

		collector:      collector.New(),
		reportInterval: defaultReportInterval * time.Second,
		firstReady:     make(chan struct{}),
	}
}

func (a *Agent) getReportInterval() time.Duration {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.reportInterval
}

// Run starts the main reporting loop. Blocks until ctx is cancelled, then
// returns nil; returns a non-nil error only for a startup failure. Callers
// (the console path and the Windows service handler) propagate that error so a
// bad start is reported through the normal exit path — never via os.Exit, which
// would bypass the service control manager's clean-stop protocol.
func (a *Agent) Run(ctx context.Context) error {
	log.Info("agent started")

	// Start background metrics collection
	go a.collectLoop(ctx)

	// Wait for first metrics to be collected (with timeout)
	select {
	case <-ctx.Done():
		return nil
	case <-a.firstReady:
	case <-time.After(2 * time.Minute):
		return fmt.Errorf("failed to collect initial metrics within 2 minutes — check system permissions")
	}

	// First send immediately
	a.send(ctx)

	ticker := time.NewTicker(a.getReportInterval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("agent stopping")
			return nil
		case <-ticker.C:
			prevInterval := a.getReportInterval()
			a.send(ctx)
			newInterval := a.getReportInterval()
			if newInterval != prevInterval {
				ticker.Reset(newInterval)
			}
		}
	}
}

// collectLoop continuously collects metrics in the background.
func (a *Agent) collectLoop(ctx context.Context) {
	firstOnce := sync.Once{}

	for {
		metrics, err := a.collector.Collect(ctx)
		if err != nil {
			log.WithError(err).Error("failed to collect metrics")
		} else {
			a.metricsMu.Lock()
			a.latestMetrics = metrics
			a.metricsMu.Unlock()
			firstOnce.Do(func() { close(a.firstReady) })
		}

		timer := time.NewTimer(a.getReportInterval() / 2)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (a *Agent) send(ctx context.Context) {
	a.metricsMu.RLock()
	orig := a.latestMetrics
	a.metricsMu.RUnlock()

	if orig == nil {
		return
	}

	// Copy to avoid mutating the shared object
	metrics := *orig
	metrics.AgentVersion = a.version

	a.mu.RLock()
	metrics.ServerID = a.serverID
	metrics.OrganizationID = a.organizationID
	a.mu.RUnlock()

	log.WithFields(log.Fields{
		"cpu":    metrics.CPU,
		"mem":    metrics.Memory,
		"disks":  len(metrics.Disks),
		"netIn":  metrics.Network.InBytesPerSec,
		"netOut": metrics.Network.OutBytesPerSec,
	}).Debug("sending metrics")

	config, err := a.client.SendMetrics(ctx, &metrics)
	if err != nil {
		log.WithError(err).Error("failed to send metrics")
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	// Cache server identity
	a.serverID = config.ServerID
	a.organizationID = config.OrganizationID

	if config.ReportInterval > 0 {
		a.reportInterval = clampDuration(
			time.Duration(config.ReportInterval)*time.Second,
			minReportInterval, maxReportInterval,
		)
	} else {
		a.reportInterval = defaultReportInterval * time.Second
	}

	log.Debug("metrics reported successfully")
}

func clampDuration(d, min, max time.Duration) time.Duration {
	if d < min {
		return min
	}
	if d > max {
		return max
	}
	return d
}
