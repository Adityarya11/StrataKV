package main

import (
	"testing"
	"time"

	stratakv "github.com/Adityarya11/StrataKV/v2/engine"
)

func validConfig() config {
	return config{
		workload:   "a",
		records:    100,
		threads:    1,
		duration:   time.Second,
		dist:       "zipfian",
		sync:       "never",
		syncEvery:  10 * time.Millisecond,
		memtableKB: 1024,
		maxWriteMB: 1,
	}
}

func TestOptionsFollowTheFlags(t *testing.T) {
	c := validConfig()
	c.sync = "interval"
	c.syncEvery = 100 * time.Millisecond
	c.memtableKB = 256
	c.autoCompact = 8

	want := stratakv.DefaultOptions()
	want.Sync = stratakv.SyncInterval
	want.SyncEvery = 100 * time.Millisecond
	want.MemTableSize = 256 << 10
	want.CompactAfterSegments = 8

	if got := c.options(); got != want {
		t.Errorf("options = %+v, want %+v", got, want)
	}

	c = validConfig()
	for name, mode := range map[string]stratakv.SyncMode{
		"always": stratakv.SyncAlways,
		"never":  stratakv.SyncNever,
	} {
		c.sync = name
		if got := c.options().Sync; got != mode {
			t.Errorf("-sync %s gives %s", name, got)
		}
	}
}

func TestValidateChecksTheEngineFlags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config)
		ok     bool
	}{
		{"defaults", func(c *config) {}, true},
		{"sync interval", func(c *config) { c.sync = "interval" }, true},
		{"sync interval, no period", func(c *config) { c.sync = "interval"; c.syncEvery = 0 }, false},
		{"unknown sync", func(c *config) { c.sync = "sometimes" }, false},
		{"memtable of 0", func(c *config) { c.memtableKB = 0 }, false},
		{"memtable of 64 MiB", func(c *config) { c.memtableKB = 64 << 10 }, true},
		{"memtable over the limit", func(c *config) { c.memtableKB = maxMemtableKB + 1 }, false},
		{"auto-compact at 2", func(c *config) { c.autoCompact = 2 }, true},
		{"auto-compact at 1", func(c *config) { c.autoCompact = 1 }, false},
		{"auto-compact below 0", func(c *config) { c.autoCompact = -1 }, false},
		{"auto-compact and compact-at", func(c *config) { c.autoCompact = 8; c.compactAt = 8 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.change(&c)

			_, err := c.validate()
			if tc.ok && err != nil {
				t.Errorf("rejected: %v", err)
			}
			if !tc.ok && err == nil {
				t.Error("accepted")
			}
		})
	}
}
