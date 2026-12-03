package plugin

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
)

const crashTestCode = `module.exports = { platform: "崩溃保护 Crash", search: async () => ({ isEnd: true, data: [] }) }`

func markerPath(dir, id string) string { return filepath.Join(dir, id, crashMarker) }

func markerExists(t *testing.T, dir, id string) bool {
	t.Helper()
	_, err := os.Lstat(markerPath(dir, id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// A plugin whose load killed the process (simulated by the marker a load
// leaves behind when it never returns) is skipped on the next start instead of
// crashing it again, until the user re-enables it.
func TestLoadAllSkipsPluginThatCrashedWhileLoading(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	reg := provider.NewRegistry()
	m := newTestManager(t, dir, reg)
	st, err := m.Install(context.Background(), crashTestCode, "file")
	if err != nil {
		t.Fatal(err)
	}
	id := st.ID
	if markerExists(t, dir, id) {
		t.Fatal("install left a crash marker")
	}

	// A normal load removes its marker.
	m = newTestManager(t, dir, reg)
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Get(id); got.Error != "" || !got.Enabled {
		t.Fatalf("normal load: %+v", got)
	}
	if markerExists(t, dir, id) {
		t.Fatal("successful load left its crash marker")
	}

	// Simulate a process that died while loading the plugin.
	if err := os.WriteFile(markerPath(dir, id), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for restart := 0; restart < 2; restart++ {
		reg = provider.NewRegistry()
		m = newTestManager(t, dir, reg)
		m.loadOne = func(ctx context.Context, id string, opts options) *entry {
			e := m.loadEntry(ctx, id, opts)
			if e.inst != nil {
				t.Errorf("restart %d: plugin with a crash marker was loaded", restart)
			}
			return e
		}
		if err := m.LoadAll(); err != nil {
			t.Fatal(err)
		}
		got, ok := m.Get(id)
		if !ok || got.Error != errCrashedLoad || got.Enabled || got.Name != "崩溃保护 Crash" {
			t.Fatalf("restart %d: status = %+v", restart, got)
		}
		if _, ok := reg.Get(id); ok {
			t.Fatalf("restart %d: skipped plugin is registered", restart)
		}
		if !markerExists(t, dir, id) {
			t.Fatalf("restart %d: marker removed before the user retried", restart)
		}
	}

	// Disabling keeps it skipped; enabling is the explicit retry.
	m.loadOne = m.loadEntry
	if st, err := m.SetEnabled(id, false); err != nil || st.Enabled {
		t.Fatalf("disable: %+v, %v", st, err)
	}
	st, err = m.SetEnabled(id, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Error != "" || !st.Enabled || len(st.Capabilities) == 0 {
		t.Fatalf("retry: %+v", st)
	}
	if _, ok := reg.Searcher(id); !ok {
		t.Fatal("retried plugin is not registered")
	}
	if markerExists(t, dir, id) {
		t.Fatal("retry left its crash marker")
	}
	if rec := readRec(t, dir, id); !rec.Enabled {
		t.Fatalf("record after retry = %+v", rec)
	}

	// The next start loads it normally again.
	m = newTestManager(t, dir, provider.NewRegistry())
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Get(id); got.Error != "" || !got.Enabled {
		t.Fatalf("after retry restart: %+v", got)
	}
}

// Reinstalling replaces the code, so a marker left by the old code is cleared.
func TestInstallClearsCrashMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	reg := provider.NewRegistry()
	m := newTestManager(t, dir, reg)
	st, err := m.Install(context.Background(), crashTestCode, "file")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath(dir, st.ID), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m = newTestManager(t, dir, reg)
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Get(st.ID); got.Error != errCrashedLoad {
		t.Fatalf("status = %+v", got)
	}
	st, err = m.Install(context.Background(), crashTestCode, "file")
	if err != nil {
		t.Fatal(err)
	}
	if st.Error != "" || markerExists(t, dir, st.ID) {
		t.Fatalf("reinstall: %+v, marker exists = %v", st, markerExists(t, dir, st.ID))
	}
	m = newTestManager(t, dir, provider.NewRegistry())
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Get(st.ID); got.Error != "" {
		t.Fatalf("after reinstall restart: %+v", got)
	}
}
