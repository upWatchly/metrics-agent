package client

// MetricsReport is the payload sent to the backend each cycle.
type MetricsReport struct {
	ServerID       string       `json:"serverId,omitempty"`
	OrganizationID string       `json:"organizationId,omitempty"`
	AgentVersion   string       `json:"agentVersion,omitempty"`
	Hostname       string       `json:"hostname"`
	PublicIPv4     string       `json:"publicIpv4,omitempty"`
	PublicIPv6     string       `json:"publicIpv6,omitempty"`
	OS             string       `json:"os"`
	KernelVersion  string       `json:"kernelVersion"`
	CPU            float64      `json:"cpu"`
	CPUUser        float64      `json:"cpuUser"`
	CPUSystem      float64      `json:"cpuSystem"`
	CPUCores       int          `json:"cpuCores"`
	Memory         Memory       `json:"memory"`
	Disks          []DiskReport `json:"disks"`
	Network        Network      `json:"network"`
	Load           Load         `json:"load"`
	Uptime         uint64       `json:"uptime"`
}

type Memory struct {
	UsedBytes  uint64 `json:"usedBytes"`
	TotalBytes uint64 `json:"totalBytes"`
}

type DiskReport struct {
	MountPoint string `json:"mountPoint"`
	UsedBytes  uint64 `json:"usedBytes"`
	TotalBytes uint64 `json:"totalBytes"`
	// Absent where the filesystem has no fixed number of inodes (NTFS, btrfs, FAT).
	InodesUsed  *uint64 `json:"inodesUsed,omitempty"`
	InodesTotal *uint64 `json:"inodesTotal,omitempty"`
}

type Network struct {
	InBytesPerSec  uint64 `json:"inBytesPerSec"`
	OutBytesPerSec uint64 `json:"outBytesPerSec"`
}

type Load struct {
	Load1m  float64 `json:"load1m"`
	Load5m  float64 `json:"load5m"`
	Load15m float64 `json:"load15m"`
}

// ServerConfig is the configuration returned by the backend.
type ServerConfig struct {
	ReportInterval int    `json:"reportInterval"`
	ServerID       string `json:"serverId"`
	OrganizationID string `json:"organizationId"`
}
