package install

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testMainJar, testDepJar = "Blamely-intellij/lib/Blamely-intellij-1.8.7.jar", "Blamely-intellij/lib/kotlin-stdlib.jar"

// The main jar carries its version in the name, a dependency jar does not: only the
// latter is overwritten by the new package.
var (
	oldPlugin = map[string]string{testMainJar: "main 1.8.7", testDepJar: "kotlin old"}
	newPlugin = map[string]string{
		"Blamely-intellij/lib/Blamely-intellij-1.8.8.jar": "main 1.8.8",
		testDepJar: "kotlin new",
	}
)

func pluginZip(t *testing.T, files map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), localJetBrainsZipName)
	if err := os.WriteFile(p, zipOf(t, files), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// assertPlugins checks the full content of pluginsDir, so an old jar next to the new
// one, a missing jar and a leftover staging directory all fail.
func assertPlugins(t *testing.T, pluginsDir string, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(pluginsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(pluginsDir, p)
		if d.IsDir() {
			if strings.HasPrefix(rel, pluginStagingPrefix) {
				t.Errorf("staging leftover: %s", rel)
			}
			return nil
		}
		b, err := os.ReadFile(p)
		got[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("plugins dir holds %v\nwant %v", got, want)
	}
}

func assertReplaceRefused(t *testing.T, res []JetBrainsPluginResult) {
	t.Helper()
	if len(res) != 1 || res[0].Err == nil || res[0].Installed || res[0].Updated {
		t.Fatalf("a refused replacement must be reported as an error: %+v", res)
	}
	if msg := res[0].Err.Error(); !strings.Contains(msg, "close GoLand and run the install again") {
		t.Errorf("error doesn't tell the user what to do: %s", msg)
	}
}

func stubRename(t *testing.T, f func(from, to string) error) {
	t.Helper()
	prev := osRename
	osRename = f
	t.Cleanup(func() { osRename = prev })
}

func TestReplaceJetBrainsPluginLeavesOnlyNewVersion(t *testing.T) {
	pluginsDir := fakeGoLand(t, "261.1")
	writeTree(t, pluginsDir, oldPlugin)
	writeTree(t, pluginsDir, map[string]string{
		"Blamely-intellij-old/lib/a.jar": "renamed duplicate",
		"other-plugin/lib/b.jar":         "not ours",
	})

	res := InstallJetBrainsPluginFromZip(pluginZip(t, newPlugin), false)
	if len(res) != 1 || res[0].Err != nil || !res[0].Updated {
		t.Fatalf("unexpected result: %+v", res)
	}
	want := maps.Clone(newPlugin)
	want["other-plugin/lib/b.jar"] = "not ours"
	assertPlugins(t, pluginsDir, want)
}

// Each rename of the swap fails in turn: the old version must come back every time.
func TestReplaceJetBrainsPluginRollsBack(t *testing.T) {
	old := maps.Clone(oldPlugin)
	old["Blamely-intellij-old/lib/a.jar"] = "renamed duplicate"
	for failAt := 1; failAt <= 3; failAt++ { // two old dirs out, one new dir in
		pluginsDir := fakeGoLand(t, "261.1")
		writeTree(t, pluginsDir, old)
		n := 0
		stubRename(t, func(from, to string) error {
			if n++; n == failAt {
				return errors.New("in use")
			}
			return os.Rename(from, to)
		})
		res := InstallJetBrainsPluginFromZip(pluginZip(t, newPlugin), false)
		if n < failAt {
			t.Fatalf("rename %d never happened", failAt)
		}
		assertReplaceRefused(t, res)
		assertPlugins(t, pluginsDir, old)
	}
}

func TestReplaceJetBrainsPluginBadZipKeepsOld(t *testing.T) {
	pluginsDir := fakeGoLand(t, "261.1")
	writeTree(t, pluginsDir, oldPlugin)
	notZip := filepath.Join(t.TempDir(), "bad.zip")
	if err := os.WriteFile(notZip, []byte("not a zip"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, zipPath := range []string{notZip, pluginZip(t, map[string]string{"readme.txt": "x"})} {
		res := InstallJetBrainsPluginFromZip(zipPath, false)
		if len(res) != 1 || res[0].Err == nil {
			t.Fatalf("bad zip must be an error: %+v", res)
		}
		assertPlugins(t, pluginsDir, oldPlugin)
	}
}

// When even the rollback fails, the old version must survive in staging and the next
// run must bring it back, even if that run can't install anything itself.
func TestReplaceJetBrainsPluginRecoversInterruptedSwap(t *testing.T) {
	pluginsDir := fakeGoLand(t, "261.1")
	writeTree(t, pluginsDir, oldPlugin)
	n := 0
	stubRename(t, func(from, to string) error {
		if n++; n > 1 {
			return errors.New("in use")
		}
		return os.Rename(from, to)
	})
	assertReplaceRefused(t, InstallJetBrainsPluginFromZip(pluginZip(t, newPlugin), false))
	if hasJetBrainsPlugin(pluginsDir) {
		t.Fatal("test setup: the rollback was meant to fail")
	}

	osRename = os.Rename
	res := InstallJetBrainsPluginFromZip(pluginZip(t, map[string]string{"readme.txt": "x"}), false)
	if len(res) != 1 || res[0].Err == nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	assertPlugins(t, pluginsDir, oldPlugin)
}

func TestReplaceJetBrainsPluginSweepsOldStaging(t *testing.T) {
	pluginsDir := fakeGoLand(t, "261.1")
	writeTree(t, pluginsDir, oldPlugin)
	writeTree(t, filepath.Join(pluginsDir, pluginStagingPrefix+"1"), map[string]string{"old/Blamely-intellij/lib/x.jar": "older"})

	res := InstallJetBrainsPluginFromZip(pluginZip(t, newPlugin), false)
	if len(res) != 1 || res[0].Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	assertPlugins(t, pluginsDir, newPlugin)
}

func TestUninstallJetBrainsPluginsRemovesStaging(t *testing.T) {
	pluginsDir := t.TempDir()
	writeTree(t, pluginsDir, oldPlugin)
	writeTree(t, filepath.Join(pluginsDir, pluginStagingPrefix+"1"), map[string]string{"trash/x.jar": "x"})
	if err := UninstallJetBrainsPlugins([]string{pluginsDir}); err != nil {
		t.Fatal(err)
	}
	assertPlugins(t, pluginsDir, nil)
}
