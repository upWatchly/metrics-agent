package collector

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/shirou/gopsutil/v4/disk"
	"github.com/upwatchly/metrics-agent/internal/client"
)

func TestInodes(t *testing.T) {
	for name, tc := range map[string]struct {
		total, free uint64
		want        string
	}{
		"ext4":                 {total: 1000, free: 20, want: `,"inodesUsed":980,"inodesTotal":1000`},
		"exhausted":            {total: 1000, free: 0, want: `,"inodesUsed":1000,"inodesTotal":1000`},
		"empty":                {total: 1000, free: 1000, want: `,"inodesUsed":0,"inodesTotal":1000`},
		"no inodes, as btrfs":  {},
		"more free than total": {total: 10, free: 20},
		"nonsense total":       {total: math.MaxUint64, free: 1},
	} {
		t.Run(name, func(t *testing.T) {
			rep := client.DiskReport{MountPoint: "/", UsedBytes: 1, TotalBytes: 2}
			rep.InodesUsed, rep.InodesTotal = inodes(&disk.UsageStat{InodesTotal: tc.total, InodesFree: tc.free})
			got, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"mountPoint":"/","usedBytes":1,"totalBytes":2` + tc.want + `}`; string(got) != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}
