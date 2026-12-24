package install

import (
	"archive/zip"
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

func TestInstallJetBrainsPluginFromLocalZip(t *testing.T) {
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
		DataDirectoryName: "BlamelyTestGoLand", BuildNumber: "261.1"})
	if err := os.WriteFile(filepath.Join(infoDir, "product-info.json"), info, 0o644); err != nil {
		t.Fatal(err)
	}

	zipPath := filepath.Join(t.TempDir(), localJetBrainsZipName)
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	if _, err := zw.Create("Blamely-intellij/lib/plugin.jar"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(zw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}

	res := InstallJetBrainsPluginFromZip(zipPath, false)
	if len(res) != 1 || res[0].Err != nil || !res[0].Installed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !fileExists(filepath.Join(configDir, "plugins", "Blamely-intellij", "lib", "plugin.jar")) {
		t.Error("plugin not extracted into the IDE's plugins dir")
	}
}
