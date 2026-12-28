//go:build windows

package install

import (
	"path/filepath"
	"syscall"
	"testing"
)

// holdOpen opens a file the way a running IDE does, readable by others but not
// deletable, and returns the function that lets go of it.
func holdOpen(t *testing.T, path string) (release func()) {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	open := true
	release = func() {
		if open {
			open = false
			_ = syscall.CloseHandle(h)
		}
	}
	t.Cleanup(release)
	return release
}

// The regressions: a locked dependency jar left the plugin half deleted, a locked
// main jar left the old and new main jars side by side and reported success.
func TestReplaceJetBrainsPluginLockedJar(t *testing.T) {
	for name, jar := range map[string]string{"dependency jar": testDepJar, "main jar": testMainJar} {
		t.Run(name, func(t *testing.T) {
			pluginsDir := fakeGoLand(t, "261.1")
			writeTree(t, pluginsDir, oldPlugin)
			zipPath := pluginZip(t, newPlugin)
			release := holdOpen(t, filepath.Join(pluginsDir, filepath.FromSlash(jar)))

			res := InstallJetBrainsPluginFromZip(zipPath, false)
			assertReplaceRefused(t, res)
			if !ideRunningLockErr(res[0].Err) {
				t.Errorf("not recognised as an open IDE, so an interactive run would not offer a retry: %v", res[0].Err)
			}
			assertPlugins(t, pluginsDir, oldPlugin)

			release()
			res = InstallJetBrainsPluginFromZip(zipPath, false)
			if len(res) != 1 || res[0].Err != nil || !res[0].Updated {
				t.Fatalf("after closing the IDE: %+v", res)
			}
			assertPlugins(t, pluginsDir, newPlugin)
		})
	}
}
