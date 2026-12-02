package config

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	crcpreset "github.com/crc-org/crc/v2/pkg/crc/preset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression test for https://github.com/crc-org/crc/issues/5486
// The daemon REST API accesses the configuration from multiple goroutines,
// this test mimics concurrent GET/POST/DELETE /api/config requests.
// It must be run with -race to reliably detect unsynchronized accesses.
func TestConcurrentAccess(t *testing.T) {
	validateMemory = validateMemoryNoPhysicalCheck
	storage, err := NewViperStorage(filepath.Join(t.TempDir(), "crc.json"), "CRC")
	require.NoError(t, err)
	cfg := New(storage, NewEmptyInMemorySecretStorage())
	RegisterSettings(cfg)

	const readers = 8
	const iterations = 20

	var wg sync.WaitGroup

	// GET /api/config
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				UpdateDefaults(cfg)
				_ = cfg.AllConfigs()
				_ = cfg.AllSettings()
				_ = cfg.Get(CPUs)
			}
		}()
	}

	// POST/DELETE /api/config
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < iterations; j++ {
			_, err := cfg.Set(CPUs, 8)
			assert.NoError(t, err)
			_, err = cfg.Unset(CPUs)
			assert.NoError(t, err)
		}
	}()

	// Changing the preset triggers the presetChanged notifier, and setting
	// the default preset goes through the Set -> Unset code path
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < iterations; j++ {
			_, err := cfg.Set(Preset, crcpreset.Microshift.String())
			assert.NoError(t, err)
			_, err = cfg.Set(Preset, crcpreset.OpenShift.String())
			assert.NoError(t, err)
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for concurrent config accesses, Config locking is probably deadlocked")
	}
}
