package collector

import (
	"context"

	"fmt"
	"io"

	"net/http"
	"runtime"

	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	gnet "github.com/shirou/gopsutil/v4/net"

	log "github.com/sirupsen/logrus"

	"github.com/upwatchly/metrics-agent/internal/client"
)

const diskTimeout = 2 * time.Second

// Collector gathers system metrics.
type Collector struct {
	// Network state protected by netMu
	netMu      sync.Mutex
	prevNetIn  uint64
	prevNetOut uint64
	prevTime   time.Time

	ipv4 string
	ipv6 string

	// Cached static info
	hostname      string
	os            string
	kernelVersion string
	cpuCores      int

	// Disk-probe guards. On Windows disk.Usage ends in a blocking syscall
	// (GetDiskFreeSpaceExW) that ignores our timeout, so a wedged drive keeps
	// its goroutine (and a pinned OS thread) alive until the OS returns. Cap
	// in-flight probes at one per mountpoint and serve the last good value while
	// one is outstanding, so a dead drive can't accumulate goroutines.
	diskMu             sync.Mutex
	diskInflight       map[string]bool
	partitionsInflight bool
	lastDisk           map[string]client.DiskReport
	lastDiskList       []client.DiskReport
}

// New creates a new Collector, detects public IPs and takes initial network baseline.
func New() *Collector {
	c := &Collector{
		diskInflight: make(map[string]bool),
		lastDisk:     make(map[string]client.DiskReport),
	}
	c.detectPublicIPs()
	c.cacheStaticInfo()
	c.snapshotNetwork()
	return c
}

func (c *Collector) cacheStaticInfo() {
	info, err := host.Info()
	if err != nil {
		log.WithError(err).Warn("failed to get host info")
		return
	}
	c.hostname = info.Hostname
	platform := info.Platform
	if len(platform) > 0 {
		platform = strings.ToUpper(platform[:1]) + platform[1:]
	}
	c.os = fmt.Sprintf("%s %s", platform, info.PlatformVersion)
	c.kernelVersion = info.KernelVersion

	cores, err := cpu.Counts(true)
	if err == nil {
		c.cpuCores = cores
	}
}

func (c *Collector) detectPublicIPs() {
	var wg sync.WaitGroup
	var ipv4, ipv6 string

	wg.Add(2)
	go func() {
		defer wg.Done()
		ipv4 = fetchIP("https://api4.ipify.org")
	}()
	go func() {
		defer wg.Done()
		ipv6 = fetchIP("https://api6.ipify.org")
	}()
	wg.Wait()

	c.ipv4 = ipv4
	c.ipv6 = ipv6
	log.WithFields(log.Fields{"ipv4": c.ipv4, "ipv6": c.ipv6}).Info("detected public IPs")
}

func fetchIP(url string) string {
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

func (c *Collector) snapshotNetwork() {
	counters, err := gnet.IOCounters(false)
	if err == nil && len(counters) > 0 {
		c.prevNetIn = counters[0].BytesRecv
		c.prevNetOut = counters[0].BytesSent
	}
	c.prevTime = time.Now()
}

// Collect gathers all system metrics into a MetricsReport.
func (c *Collector) Collect(ctx context.Context) (*client.MetricsReport, error) {
	report := &client.MetricsReport{
		Hostname:      c.hostname,
		PublicIPv4:    c.ipv4,
		PublicIPv6:    c.ipv6,
		OS:            c.os,
		KernelVersion: c.kernelVersion,
		CPUCores:      c.cpuCores,
	}

	// Uptime (cheap — reads /proc/uptime)
	info, err := host.InfoWithContext(ctx)
	if err == nil {
		report.Uptime = info.Uptime
	}

	// CPU usage with user/system breakdown (1-second sample).
	total, user, system, err := sampleCPU(ctx, time.Second)
	if err != nil {
		return nil, fmt.Errorf("cpu percent: %w", err)
	}
	report.CPU = round2(total)
	report.CPUUser = round2(user)
	report.CPUSystem = round2(system)

	// Memory
	vmem, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	report.Memory = client.Memory{
		UsedBytes:  vmem.Used,
		TotalBytes: vmem.Total,
	}

	// Disks
	report.Disks, err = c.collectDisks(ctx)
	if err != nil {
		return nil, fmt.Errorf("disks: %w", err)
	}

	// Network
	c.collectNetwork(report)

	// Load average
	c.collectLoad(ctx, report)

	return report, nil
}

func (c *Collector) collectNetwork(report *client.MetricsReport) {
	now := time.Now()
	counters, err := gnet.IOCounters(false)
	if err != nil || len(counters) == 0 {
		return
	}

	c.netMu.Lock()
	defer c.netMu.Unlock()

	curIn := counters[0].BytesRecv
	curOut := counters[0].BytesSent
	elapsed := now.Sub(c.prevTime).Seconds()

	// Guard against counter reset and anomalous spikes
	if elapsed > 0 && curIn >= c.prevNetIn && curOut >= c.prevNetOut {
		inRate := uint64(float64(curIn-c.prevNetIn) / elapsed)
		outRate := uint64(float64(curOut-c.prevNetOut) / elapsed)

		// Cap at 100 Gbps — anything above is an anomalous read
		const maxRate = 100 * 1024 * 1024 * 1024 / 8 // 12.5 GB/s
		if inRate <= maxRate && outRate <= maxRate {
			report.Network = client.Network{
				InBytesPerSec:  inRate,
				OutBytesPerSec: outRate,
			}
		}
	}

	c.prevNetIn = curIn
	c.prevNetOut = curOut
	c.prevTime = now
}

func (c *Collector) collectLoad(ctx context.Context, report *client.MetricsReport) {
	if runtime.GOOS != "windows" {
		avg, err := load.AvgWithContext(ctx)
		if err == nil {
			report.Load = client.Load{
				Load1m:  round2(avg.Load1),
				Load5m:  round2(avg.Load5),
				Load15m: round2(avg.Load15),
			}
		}
	}
}

func (c *Collector) collectDisks(ctx context.Context) ([]client.DiskReport, error) {
	partitions, err := c.partitionsWithHardTimeout(ctx)
	if err != nil {
		// Enumeration itself can wedge: gopsutil's disk.Partitions calls
		// GetVolumeInformationW on every volume, which blocks on a disconnected
		// mapped network drive and ignores ctx. Don't stall the cycle — serve the
		// last successful disk set instead.
		log.WithError(err).Debug("disk partition enumeration timed out/errored; serving last known disks")
		return c.snapshotLastDiskList(), nil
	}

	disks := make([]client.DiskReport, 0, len(partitions))
	for _, p := range partitions {
		mp := p.Mountpoint

		// Keep only real, fillable local disks. Platform-specific: Windows keeps
		// DRIVE_FIXED only; Linux drops virtual/pseudo fstypes, container/OS mount
		// trees, and read-only mounts.
		if !keepPartition(p) {
			continue
		}

		usage, err := c.usageWithHardTimeout(ctx, mp)
		if err != nil {
			// Timed out, errored, or a prior probe for this mount is still
			// blocked in the OS. Serve the last good value so the disk doesn't
			// vanish from the report.
			log.WithFields(log.Fields{
				"mount": mp,
			}).WithError(err).Debug("disk probe unavailable; serving last known value")
			if last, ok := c.lastDiskReport(mp); ok {
				disks = append(disks, last)
			}
			continue
		}
		if usage.Total == 0 {
			// Spurious zero for a still-present disk — prefer the last good value.
			if last, ok := c.lastDiskReport(mp); ok {
				disks = append(disks, last)
			}
			continue
		}
		rep := client.DiskReport{
			MountPoint: mp,
			UsedBytes:  usage.Used,
			TotalBytes: usage.Total,
		}
		rep.InodesUsed, rep.InodesTotal = inodes(usage)
		c.storeDiskReport(mp, rep)
		disks = append(disks, rep)
	}

	if len(disks) == 0 {
		// Enumeration succeeded but yielded nothing (transient, or everything was
		// filtered out this cycle). Prefer the last non-empty set over publishing
		// an empty one — and don't overwrite the cached list with empty.
		if last := c.snapshotLastDiskList(); len(last) > 0 {
			return last, nil
		}
	}

	c.storeLastDiskList(disks)
	return disks, nil
}

// maxExactInteger is the largest integer a JSON reader in JavaScript keeps exact.
const maxExactInteger = 1 << 53

// inodes returns how many files a filesystem holds and may hold, or nothing when
// it has no such limit or its answer makes no sense. A disk with free space still
// refuses new files once its inodes run out.
func inodes(usage *disk.UsageStat) (used, total *uint64) {
	if usage.InodesTotal == 0 || usage.InodesTotal > maxExactInteger || usage.InodesFree > usage.InodesTotal {
		return nil, nil
	}
	u, t := usage.InodesTotal-usage.InodesFree, usage.InodesTotal
	return &u, &t
}

func (c *Collector) lastDiskReport(mp string) (client.DiskReport, bool) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	rep, ok := c.lastDisk[mp]
	return rep, ok
}

func (c *Collector) storeDiskReport(mp string, rep client.DiskReport) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	c.lastDisk[mp] = rep
}

func (c *Collector) storeLastDiskList(disks []client.DiskReport) {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	c.lastDiskList = append(c.lastDiskList[:0:0], disks...) // detached copy
}

func (c *Collector) snapshotLastDiskList() []client.DiskReport {
	c.diskMu.Lock()
	defer c.diskMu.Unlock()
	if len(c.lastDiskList) == 0 {
		return nil
	}
	out := make([]client.DiskReport, len(c.lastDiskList))
	copy(out, c.lastDiskList)
	return out
}

// partitionsWithHardTimeout wraps disk.Partitions the same way usageWithHardTimeout
// wraps disk.Usage: the enumeration touches every volume (GetVolumeInformationW on
// Windows) and blocks on a disconnected network drive regardless of ctx, so a hard
// timeout is the only way to keep a dead mount from stalling the whole cycle. The
// in-flight flag caps a wedged enumeration at one live goroutine.
func (c *Collector) partitionsWithHardTimeout(ctx context.Context) ([]disk.PartitionStat, error) {
	c.diskMu.Lock()
	if c.partitionsInflight {
		c.diskMu.Unlock()
		return nil, fmt.Errorf("partition enumeration already in flight")
	}
	c.partitionsInflight = true
	c.diskMu.Unlock()

	type result struct {
		parts []disk.PartitionStat
		err   error
	}
	ch := make(chan result, 1) // buffered so an abandoned goroutine never blocks on send
	go func() {
		parts, err := disk.PartitionsWithContext(ctx, false)
		c.diskMu.Lock()
		c.partitionsInflight = false
		c.diskMu.Unlock()
		ch <- result{parts, err}
	}()

	select {
	case r := <-ch:
		return r.parts, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(diskTimeout):
		return nil, fmt.Errorf("partition enumeration timed out after %s", diskTimeout)
	}
}

// usageWithHardTimeout runs disk.Usage in a goroutine and stops waiting after
// diskTimeout even if the call itself hasn't returned. On Windows disk.Usage
// ends in the blocking GetDiskFreeSpaceExW syscall, which ignores ctx — a
// disconnected mapped network drive (Z:\ ...) can wedge it for tens of seconds
// and stall the whole collection cycle. A context timeout alone can't interrupt
// that syscall, so we abandon the goroutine (it exits when the OS finally
// returns) and move on. The per-mount in-flight flag is test-and-set atomically
// here (returning an error if a prior probe is still running), capping a wedged
// drive at exactly one live goroutine. Also honors outer ctx cancellation.
func (c *Collector) usageWithHardTimeout(ctx context.Context, mountpoint string) (*disk.UsageStat, error) {
	c.diskMu.Lock()
	if c.diskInflight[mountpoint] {
		c.diskMu.Unlock()
		return nil, fmt.Errorf("disk usage for %s already in flight", mountpoint)
	}
	c.diskInflight[mountpoint] = true
	c.diskMu.Unlock()

	type result struct {
		usage *disk.UsageStat
		err   error
	}
	ch := make(chan result, 1) // buffered so an abandoned goroutine never blocks on send
	go func() {
		u, err := disk.UsageWithContext(ctx, mountpoint)
		c.diskMu.Lock()
		delete(c.diskInflight, mountpoint)
		c.diskMu.Unlock()
		ch <- result{u, err}
	}()

	select {
	case r := <-ch:
		return r.usage, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(diskTimeout):
		return nil, fmt.Errorf("disk usage for %s timed out after %s", mountpoint, diskTimeout)
	}
}

func round2(v float64) float64 {
	return float64(int(v*100)) / 100
}

// sampleCPU takes two cpu.Times snapshots separated by `interval` and returns
// total / user / system percentages. Doing the sampling ourselves (instead of
// calling cpu.Percent) lets us derive user and system from the same window
// so the three numbers are consistent.
func sampleCPU(ctx context.Context, interval time.Duration) (total, user, system float64, err error) {
	t1, err := cpu.TimesWithContext(ctx, false)
	if err != nil || len(t1) == 0 {
		return 0, 0, 0, err
	}
	select {
	case <-ctx.Done():
		return 0, 0, 0, ctx.Err()
	case <-time.After(interval):
	}
	t2, err := cpu.TimesWithContext(ctx, false)
	if err != nil || len(t2) == 0 {
		return 0, 0, 0, err
	}

	totalDelta := t2[0].Total() - t1[0].Total()
	if totalDelta <= 0 {
		return 0, 0, 0, nil
	}
	idleDelta := t2[0].Idle - t1[0].Idle
	userDelta := t2[0].User - t1[0].User
	systemDelta := t2[0].System - t1[0].System

	total = (totalDelta - idleDelta) / totalDelta * 100
	user = userDelta / totalDelta * 100
	system = systemDelta / totalDelta * 100
	return total, user, system, nil
}
