package install

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLocalPlugins(t *testing.T) {
	dir := t.TempDir()

	if v, j, err := localPlugins(""); v != "" || j != "" || err != nil {
		t.Fatalf("no dir: got %q %q %v", v, j, err)
	}
	if _, _, err := localPlugins(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing dir must be an error, not a silent download")
	}

	vsix := filepath.Join(dir, localVSIXName)
	if err := os.WriteFile(vsix, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, j, err := localPlugins(dir)
	if err != nil || v != vsix || j != "" {
		t.Fatalf("only the vsix is present: got %q %q %v", v, j, err)
	}
}

// fakeVSCode puts a `code` CLI on PATH that already has the extension and
// records every call, and makes it the only known editor.
func fakeVSCode(t *testing.T) (calls func() string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI is a shell script")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\necho \"$@\" >> '" + logPath + "'\n" +
		"[ \"$1\" = --list-extensions ] && echo " + blamelyExtensionID + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "code"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	prev := editorExtensionTargets
	editorExtensionTargets = []editorExtensionTarget{{Label: "VS Code", PathNames: []string{"code"}}}
	t.Cleanup(func() { editorExtensionTargets = prev })
	return func() string {
		b, _ := os.ReadFile(logPath)
		return string(b)
	}
}

func stubDownloadVSIX(t *testing.T, f func() (string, error)) {
	t.Helper()
	prev := downloadVSIX
	downloadVSIX = f
	t.Cleanup(func() { downloadVSIX = prev })
}

func TestInstallEditorExtensionsUsesLocalVSIX(t *testing.T) {
	calls := fakeVSCode(t)
	stubDownloadVSIX(t, func() (string, error) {
		t.Error("must not download when a local vsix is given")
		return "", errors.New("offline")
	})
	vsix := filepath.Join(t.TempDir(), localVSIXName)
	if err := os.WriteFile(vsix, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := InstallEditorExtensions(vsix)
	if len(res) != 1 || res[0].Err != nil || !res[0].Updated {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := calls(); !strings.Contains(got, "--install-extension "+vsix+" --force") {
		t.Errorf("local vsix not installed; calls:\n%s", got)
	}
	if !fileExists(vsix) {
		t.Error("the bundled vsix must survive the install, a repair needs it again")
	}
}

// The regression: offline, the old extension was removed and nothing replaced it.
func TestInstallEditorExtensionsOfflineKeepsExisting(t *testing.T) {
	calls := fakeVSCode(t)
	stubDownloadVSIX(t, func() (string, error) { return "", errors.New("offline") })

	InstallEditorExtensions("")
	if got := calls(); strings.Contains(got, "--uninstall-extension") {
		t.Errorf("existing extension removed with no replacement in hand; calls:\n%s", got)
	}
}

// fakeGoLand sets up one detected JetBrains IDE and returns its plugins dir.
func fakeGoLand(t *testing.T, build string) string {
	t.Helper()
	home := fakeHomeDir(t)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv("APPDATA", filepath.Join(home, "roaming"))
	t.Setenv("ProgramFiles", "")
	t.Setenv("ProgramFiles(x86)", "")

	var infoDir string
	switch runtime.GOOS {
	case "darwin":
		infoDir = filepath.Join(home, "Applications", "GoLand.app", "Contents", "Resources")
	case "windows":
		infoDir = filepath.Join(home, "local", "Programs", "GoLand")
	default:
		infoDir = filepath.Join(home, ".local", "share", "JetBrains", "Toolbox", "apps", "goland")
	}
	_, configBase := jetbrainsInfoPathsAndConfigBase(home)
	configDir := filepath.Join(configBase, "BlamelyTestGoLand")
	for _, d := range []string{infoDir, configDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	info, _ := json.Marshal(productInfo{Name: "GoLand", ProductCode: "GO",
		DataDirectoryName: "BlamelyTestGoLand", BuildNumber: build})
	if err := os.WriteFile(filepath.Join(infoDir, "product-info.json"), info, 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(configDir, "plugins")
}

// zipOf returns a zip archive holding the given files.
func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakePluginZip writes a plugin package shaped like the real one.
func fakePluginZip(t *testing.T, since string) string {
	t.Helper()
	jar := zipOf(t, map[string]string{"META-INF/plugin.xml": `<idea-plugin><idea-version since-build="` + since + `"/></idea-plugin>`})
	p := filepath.Join(t.TempDir(), localJetBrainsZipName)
	if err := os.WriteFile(p, zipOf(t, map[string]string{"Blamely-intellij/lib/plugin.jar": string(jar)}), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallJetBrainsPluginFromLocalZip(t *testing.T) {
	pluginsDir := fakeGoLand(t, "261.1")
	res := InstallJetBrainsPluginFromZip(fakePluginZip(t, "232.8660"), false)
	if len(res) != 1 || res[0].Err != nil || !res[0].Installed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !fileExists(filepath.Join(pluginsDir, "Blamely-intellij", "lib", "plugin.jar")) {
		t.Error("plugin not extracted into the IDE's plugins dir")
	}
}

func TestInstallJetBrainsPluginSkipsTooOldIDE(t *testing.T) {
	pluginsDir := fakeGoLand(t, "231.9423.9")
	existing := filepath.Join(pluginsDir, "Blamely-intellij", "lib", "old.jar")
	if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := InstallJetBrainsPluginFromZip(fakePluginZip(t, "232.8660"), false)
	if len(res) != 1 || res[0].Err == nil || res[0].Installed || res[0].Updated {
		t.Fatalf("an IDE below since-build must be reported, not installed into: %+v", res)
	}
	if !fileExists(existing) {
		t.Error("the plugin already in the old IDE must be left alone")
	}
}

func TestBuildAtLeast(t *testing.T) {
	for _, c := range []struct {
		build, since string
		want         bool
	}{
		{"GO-231.9423.9", "232.8660", false},
		{"IU-232.8659.9", "232.8660", false},
		{"IU-232.8660", "232.8660", true},
		{"IU-232.8660.185", "232.8660", true},
		{"IU-261.1", "232.8660", true},
		{"IU-232", "232.8660", false},
		{"IU-261.1", "", true},
		{"weird", "232.8660", true},
	} {
		if got := buildAtLeast(c.build, c.since); got != c.want {
			t.Errorf("buildAtLeast(%q, %q) = %v, want %v", c.build, c.since, got, c.want)
		}
	}
}

// The marketplace API returns every update whatever build it is asked about.
func TestNewestCompatible(t *testing.T) {
	updates := []marketplaceUpdate{{File: "new.zip", Since: "232.8660"}, {File: "old.zip", Since: "223"}}
	if got, err := newestCompatible(updates, "GO-261.1"); got != "new.zip" || err != nil {
		t.Errorf("current IDE: got %q, %v", got, err)
	}
	if got, err := newestCompatible(updates, "GO-231.1"); got != "old.zip" || err != nil {
		t.Errorf("older IDE should get the older update: got %q, %v", got, err)
	}
	if got, err := newestCompatible(updates, "GO-203.1"); err == nil {
		t.Errorf("unsupported IDE: got %q, want an error", got)
	}
}
