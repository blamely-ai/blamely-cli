package install

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/blamely/blamely/internal/config"
)

// blamelyJetBrainsPluginID is the numeric JetBrains Marketplace id for Blamely
// (xmlId "ai.blamely"): https://plugins.jetbrains.com/plugin/31746-blamely
const blamelyJetBrainsPluginID = 31746

// blamelyJetBrainsDirGlob matches the plugin's installed directory name across
// versions. JetBrains plugin distribution zips contain a single top-level
// directory named after the Gradle project ("Blamely-intellij[-suffix]"),
// which lands directly under <configDir>/plugins/ once unzipped — this glob
// is how we recognise "already installed" and what `uninstall` removes.
const blamelyJetBrainsDirGlob = "Blamely-intellij*"

// pluginStagingPrefix names the directory a plugin replacement is prepared in. It
// lives inside plugins/ so moving in and out of it never crosses a volume, even
// when plugins/ itself is a mount or a junction. An IDE only looks for lib/,
// classes/ and META-INF/ directly inside each plugins/ entry, so the packages one
// level further down (new/<plugin>, old/<plugin>) are never loaded.
const pluginStagingPrefix = ".blamely-staging-"

// jetbrainsIDELabels is the set of JetBrains product names we offer the
// Blamely plugin to, matched against each detected IDE's product-info.json
// "name" field. Mirrors the plugin's listed compatibleVersions
// (IDEA/WEBSTORM/DATASPELL/PYCHARM/…either Ultimate or Community editions).
var jetbrainsIDELabels = map[string]bool{
	"IntelliJ IDEA":           true,
	"IntelliJ IDEA Community": true,
	"WebStorm":                true,
	"DataGrip":                true,
	"PyCharm":                 true,
	"PyCharm Community":       true,
	"PhpStorm":                true,
	"GoLand":                  true,
	"CLion":                   true,
	"RubyMine":                true,
	"Rider":                   true,
	"RustRover":               true,
	"DataSpell":               true,
}

// jetbrainsIDE is one detected JetBrains IDE installation: enough to compute
// its plugin directory and ask the marketplace for a build-compatible update.
type jetbrainsIDE struct {
	Label       string // display name, e.g. "IntelliJ IDEA"
	BuildNumber string // e.g. "IU-261.22158.277" — the marketplace compatibility query key
	PluginsDir  string // ~/Library/Application Support/JetBrains/<dataDir>/plugins
}

// productInfo is the subset of <App>.app/Contents/Resources/product-info.json
// we need. It's the same file the IDE itself reads to find its per-version
// config/plugins directory and build number — reading it directly means we
// don't have to guess from directory-naming conventions that shift release to
// release (IntelliJIdea2026.1 vs IU2026.1, seen side-by-side on this machine).
type productInfo struct {
	Name              string `json:"name"`
	ProductCode       string `json:"productCode"`
	DataDirectoryName string `json:"dataDirectoryName"`
	BuildNumber       string `json:"buildNumber"`
}

// JetBrainsPluginResult is one row of the install log's "Editors" group: the
// outcome of trying to get the Blamely plugin into a single JetBrains IDE.
type JetBrainsPluginResult struct {
	Label      string
	PluginsDir string
	Installed  bool // true when THIS run did the initial install
	Updated    bool // true when the plugin was already present and we re-extracted the latest build
	Err        error
}

// InstallJetBrainsPlugins drives the marketplace install for every detected
// JetBrains IDE: download a build-compatible plugin zip from the JetBrains
// Marketplace API and unzip it into the IDE's plugins directory — the same
// artifact "Install Plugin from Disk" consumes, just fetched headlessly.
//
// This is the fallback path, not a CLI install: JetBrains IDEs are
// single-instance, so a headless `idea installPlugins <id>` would just be
// silently forwarded to an already-running instance and do nothing useful —
// the marketplace download is the only mechanism that works regardless of
// whether the IDE is currently open.
//
// prompt allows asking the user to close a running IDE (see replaceWithCloseRetry).
func InstallJetBrainsPlugins(prompt bool) []JetBrainsPluginResult {
	ides, err := findJetBrainsIDEs()
	if err != nil || len(ides) == 0 {
		return nil
	}

	// The plugin zip is identical for every IDE whose build falls in the same
	// compatibility window (true for the 2025.x/2026.x line today), so we
	// cache the last-downloaded file and only re-fetch when the marketplace
	// hands back a different build for a given IDE.
	var cachedFile, cachedZipPath string
	defer func() {
		if cachedZipPath != "" {
			_ = os.Remove(cachedZipPath)
		}
	}()

	results := make([]JetBrainsPluginResult, 0, len(ides))
	for _, ide := range ides {
		if !jetbrainsIDELabels[ide.Label] {
			continue
		}
		r := JetBrainsPluginResult{Label: ide.Label, PluginsDir: ide.PluginsDir}
		// Reinstall on every run (don't skip when already present): this both
		// installs the plugin the first time and refreshes it to the latest
		// build-compatible version, matching the VS Code-family `--force` path
		// so a stale plugin never lingers. Only reached when installPlugins=true
		// (end-user installers), so a sideloaded dev build is never clobbered.
		alreadyPresent := hasJetBrainsPlugin(ide.PluginsDir)

		file, ferr := compatiblePluginFile(ide.BuildNumber)
		if ferr != nil {
			r.Err = ferr
			results = append(results, r)
			continue
		}
		if cachedZipPath == "" || cachedFile != file {
			if cachedZipPath != "" {
				_ = os.Remove(cachedZipPath)
				cachedZipPath = ""
			}
			zipPath, derr := downloadPluginZip(file)
			if derr != nil {
				r.Err = derr
				results = append(results, r)
				continue
			}
			cachedFile, cachedZipPath = file, zipPath
		}
		if eerr := replaceWithCloseRetry(cachedZipPath, ide.PluginsDir, ide.Label, prompt); eerr != nil {
			r.Err = eerr
		} else if alreadyPresent {
			r.Updated = true
		} else {
			r.Installed = true
		}
		results = append(results, r)
	}
	return results
}

// InstallJetBrainsPluginFromZip installs a LOCAL plugin zip into every detected
// JetBrains IDE, reusing the SAME robust discovery as the marketplace path:
// findJetBrainsIDEs walks Toolbox / Program Files / .app bundles via
// product-info.json, so it locates IDEs even before their config dir exists (the
// common reason a shell installer's "%APPDATA%\JetBrains\<ver>" glob finds
// nothing → "not find intellij"). The offline + beta installers ship the plugin
// zip themselves and call this instead of re-implementing discovery in shell.
func InstallJetBrainsPluginFromZip(zipPath string, prompt bool) []JetBrainsPluginResult {
	ides, err := findJetBrainsIDEs()
	if err != nil || len(ides) == 0 {
		return nil
	}
	since := pluginSinceBuild(zipPath)
	results := make([]JetBrainsPluginResult, 0, len(ides))
	for _, ide := range ides {
		if !jetbrainsIDELabels[ide.Label] {
			continue
		}
		r := JetBrainsPluginResult{Label: ide.Label, PluginsDir: ide.PluginsDir}
		// Before touching anything: an IDE too old for this package keeps what it has.
		if !buildAtLeast(ide.BuildNumber, since) {
			r.Err = errIDETooOld(ide.BuildNumber, since)
			results = append(results, r)
			continue
		}
		alreadyPresent := hasJetBrainsPlugin(ide.PluginsDir)
		if eerr := replaceWithCloseRetry(zipPath, ide.PluginsDir, ide.Label, prompt); eerr != nil {
			r.Err = eerr
		} else if alreadyPresent {
			r.Updated = true
		} else {
			r.Installed = true
		}
		results = append(results, r)
	}
	return results
}

// UninstallJetBrainsPlugins removes the Blamely plugin directory from every
// plugins directory in `pluginsDirs` — the set this tool installed into.
// Mirrors UninstallEditorExtensions: only ever removes what WE installed,
// never a plugin the user (or an IDE's own marketplace browser) added.
func UninstallJetBrainsPlugins(pluginsDirs []string) error {
	var firstErr error
	for _, dir := range pluginsDirs {
		if err := removeJetBrainsPlugin(dir); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// removeJetBrainsPlugin deletes every Blamely plugin directory under one IDE's
// plugins dir (there should be at most one, but a botched prior install could
// leave a renamed duplicate), and any staging leftovers. Returns the first removal
// error, if any.
func removeJetBrainsPlugin(pluginsDir string) error {
	matches, _ := filepath.Glob(filepath.Join(pluginsDir, blamelyJetBrainsDirGlob))
	matches = append(matches, pluginStagingDirs(pluginsDir)...)
	var firstErr error
	for _, m := range matches {
		if err := os.RemoveAll(m); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func hasJetBrainsPlugin(pluginsDir string) bool {
	matches, _ := filepath.Glob(filepath.Join(pluginsDir, blamelyJetBrainsDirGlob))
	return len(matches) > 0
}

// findJetBrainsIDEs scans the usual macOS app locations for JetBrains IDEs by
// reading their bundled product-info.json. Toolbox-managed and manually
// installed IDEs both end up under /Applications or ~/Applications as plain
// .app bundles (confirmed: IntelliJ IDEA + WebStorm under ~/Applications,
// DataGrip under /Applications — all Toolbox-managed on this machine).
func findJetBrainsIDEs() ([]jetbrainsIDE, error) {
	home, err := config.Home()
	if err != nil {
		return nil, err
	}

	// Per OS: every product-info.json to inspect (one per installed IDE) plus the
	// base dir holding each IDE's per-user config (where its plugins/ dir lives).
	infoPaths, configBase := jetbrainsInfoPathsAndConfigBase(home)
	if configBase == "" {
		return nil, nil // unsupported OS
	}

	var ides []jetbrainsIDE
	seen := map[string]bool{}
	for _, infoPath := range infoPaths {
		data, err := os.ReadFile(infoPath)
		if err != nil {
			continue
		}
		var pi productInfo
		if err := json.Unmarshal(data, &pi); err != nil ||
			pi.DataDirectoryName == "" || pi.BuildNumber == "" || pi.ProductCode == "" {
			continue
		}
		configDir := filepath.Join(configBase, pi.DataDirectoryName)
		if !dirExists(configDir) || seen[configDir] {
			continue // not a real per-user JetBrains config layout, or a duplicate install
		}
		seen[configDir] = true
		ides = append(ides, jetbrainsIDE{
			Label:       pi.Name,
			BuildNumber: pi.ProductCode + "-" + pi.BuildNumber,
			PluginsDir:  filepath.Join(configDir, "plugins"),
		})
	}
	return ides, nil
}

// jetbrainsInfoPathsAndConfigBase returns the product-info.json paths to inspect
// and the per-user JetBrains config base for the host OS. Every JetBrains IDE
// ships a product-info.json in its install root (under Contents/Resources on
// macOS) and keeps per-user config — including plugins/ — under a versioned
// subdir of the config base. Returns configBase=="" on an unsupported OS.
func jetbrainsInfoPathsAndConfigBase(home string) (infoPaths []string, configBase string) {
	switch runtime.GOOS {
	case "darwin":
		for _, base := range []string{"/Applications", filepath.Join(home, "Applications")} {
			matches, _ := filepath.Glob(filepath.Join(base, "*.app"))
			for _, app := range matches {
				infoPaths = append(infoPaths, filepath.Join(app, "Contents", "Resources", "product-info.json"))
			}
		}
		return infoPaths, filepath.Join(home, "Library", "Application Support", "JetBrains")
	case "windows":
		var roots []string
		if p := os.Getenv("LOCALAPPDATA"); p != "" {
			roots = append(roots,
				filepath.Join(p, "Programs"),                     // Toolbox default install root
				filepath.Join(p, "JetBrains", "Toolbox", "apps"), // Toolbox app store
			)
		}
		for _, pf := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
			if pf != "" {
				roots = append(roots, filepath.Join(pf, "JetBrains"))
			}
		}
		for _, root := range roots {
			infoPaths = append(infoPaths, findFilesUpTo(root, "product-info.json", 4)...)
		}
		appdata := os.Getenv("APPDATA")
		if appdata == "" {
			appdata = filepath.Join(home, "AppData", "Roaming")
		}
		return infoPaths, filepath.Join(appdata, "JetBrains")
	case "linux":
		roots := []string{
			filepath.Join(home, ".local", "share", "JetBrains", "Toolbox", "apps"),
			"/opt",
			filepath.Join(home, ".local", "share"),
		}
		for _, root := range roots {
			infoPaths = append(infoPaths, findFilesUpTo(root, "product-info.json", 4)...)
		}
		return infoPaths, filepath.Join(home, ".config", "JetBrains")
	default:
		return nil, ""
	}
}

// findFilesUpTo walks root up to maxDepth levels deep and returns every path whose
// base name is `name`. Bounded so a deep tree (Program Files, /opt) can't make the
// scan crawl; missing roots and permission errors are skipped.
func findFilesUpTo(root, name string, maxDepth int) []string {
	var out []string
	rootDepth := strings.Count(filepath.Clean(root), string(os.PathSeparator))
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if strings.Count(filepath.Clean(p), string(os.PathSeparator))-rootDepth > maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == name {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// marketplaceUpdate is the subset of the JetBrains Marketplace "updates" API
// response we need: https://plugins.jetbrains.com/api/plugins/<id>/updates?build=<build>
type marketplaceUpdate struct {
	Version string `json:"version"`
	File    string `json:"file"`  // relative path, e.g. "31746/1046753/Blamely-intellij-1.0.0.zip"
	Since   string `json:"since"` // lowest supported IDE build, e.g. "232.8660"
}

// compatiblePluginFile asks the marketplace for an update of the Blamely
// plugin compatible with the given IDE build (e.g. "IU-261.22158.277"),
// returning the relative file path used to build the download URL. The API
// returns updates newest-first. It does NOT filter by the build we send, so
// newestCompatible does.
func compatiblePluginFile(buildNumber string) (string, error) {
	url := fmt.Sprintf("https://plugins.jetbrains.com/api/plugins/%d/updates?build=%s",
		blamelyJetBrainsPluginID, buildNumber)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", fmt.Errorf("query marketplace: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("marketplace returned %s", resp.Status)
	}
	var updates []marketplaceUpdate
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&updates); err != nil {
		return "", fmt.Errorf("decode marketplace response: %w", err)
	}
	return newestCompatible(updates, buildNumber)
}

// newestCompatible picks the first (newest) update that supports buildNumber.
func newestCompatible(updates []marketplaceUpdate, buildNumber string) (string, error) {
	since := ""
	for _, u := range updates {
		if u.File == "" {
			continue
		}
		if buildAtLeast(buildNumber, u.Since) {
			return u.File, nil
		}
		if since == "" {
			since = u.Since
		}
	}
	if since != "" {
		return "", errIDETooOld(buildNumber, since)
	}
	return "", fmt.Errorf("no plugin build compatible with %s", buildNumber)
}

func errIDETooOld(build, since string) error {
	return fmt.Errorf("this IDE (build %s) is too old for the plugin, which needs build %s or newer — update the IDE", build, since)
}

// buildAtLeast reports whether an IDE build ("GO-231.9423.9") is at or above a
// plugin's since-build ("232.8660"). Anything it can't parse counts as compatible:
// a format we don't know must not block an install that would have worked.
func buildAtLeast(build, since string) bool {
	if i := strings.LastIndex(build, "-"); i >= 0 {
		build = build[i+1:] // drop the product code
	}
	b, s := strings.Split(build, "."), strings.Split(since, ".")
	for i, part := range s {
		want, err := strconv.Atoi(part)
		if err != nil {
			return true
		}
		have := 0
		if i < len(b) {
			if have, err = strconv.Atoi(b[i]); err != nil {
				return true
			}
		}
		if have != want {
			return have > want
		}
	}
	return true
}

// pluginSinceBuild reads the since-build a plugin package declares, from the
// META-INF/plugin.xml inside one of its lib/*.jar files. "" if it can't be read.
func pluginSinceBuild(zipPath string) string {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return ""
	}
	defer r.Close()
	for _, f := range r.File {
		if !strings.HasSuffix(f.Name, ".jar") {
			continue
		}
		data, err := readZipEntry(f)
		if err != nil {
			continue
		}
		jar, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			continue
		}
		for _, e := range jar.File {
			if e.Name != "META-INF/plugin.xml" {
				continue
			}
			data, err := readZipEntry(e)
			if err != nil {
				return ""
			}
			var manifest struct {
				IdeaVersion struct {
					SinceBuild string `xml:"since-build,attr"`
				} `xml:"idea-version"`
			}
			if xml.Unmarshal(data, &manifest) != nil {
				return ""
			}
			return manifest.IdeaVersion.SinceBuild
		}
	}
	return ""
}

func readZipEntry(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, 100<<20))
}

// downloadPluginZip fetches the plugin distribution zip into a temp file and
// returns its path; the caller removes it once every IDE has been processed.
// plugins.jetbrains.com/files/ 301-redirects to its CDN — http.Client follows
// redirects by default, so a plain GET is enough.
func downloadPluginZip(file string) (string, error) {
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Get("https://plugins.jetbrains.com/files/" + file)
	if err != nil {
		return "", fmt.Errorf("download plugin: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned %s", resp.Status)
	}

	tmp, err := os.CreateTemp("", "blamely-jetbrains-plugin-*.zip")
	if err != nil {
		return "", err
	}
	defer tmp.Close()
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, 200<<20)); err != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("save plugin zip: %w", err)
	}
	return tmp.Name(), nil
}

// extractPluginZip unpacks the plugin distribution zip into destDir, preserving
// the archive's internal layout: a single top-level directory (e.g.
// "Blamely-intellij/") that is the installed plugin's directory.
func extractPluginZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open plugin zip: %w", err)
	}
	defer r.Close()

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	cleanRoot := filepath.Clean(destDir) + string(os.PathSeparator)
	for _, f := range r.File {
		dest := filepath.Join(destDir, f.Name)
		if !strings.HasPrefix(dest, cleanRoot) {
			return fmt.Errorf("plugin zip entry escapes destination: %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := writeZipEntry(f, dest); err != nil {
			return err
		}
	}
	return nil
}

// replaceJetBrainsPlugin installs the plugin zip into pluginsDir in place of any
// version already there, all or nothing: on success only the new version is left, on
// error the old one is still complete.
//
// The zip is unpacked into a staging directory first, so a bad zip or a full disk
// never touches the installed plugin. The swap itself only renames directories.
// Windows refuses to rename a directory while a file below it is open, whichever jar
// that is, so a running IDE stops us before anything has changed.
func replaceJetBrainsPlugin(zipPath, pluginsDir, label string) error {
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return err
	}
	recoverPluginStaging(pluginsDir)

	staging, err := os.MkdirTemp(pluginsDir, pluginStagingPrefix+"*")
	if err != nil {
		return err
	}
	newDir, oldDir := filepath.Join(staging, "new"), filepath.Join(staging, "old")
	if err := extractPluginZip(zipPath, newDir); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	fresh, _ := filepath.Glob(filepath.Join(newDir, blamelyJetBrainsDirGlob))
	if len(fresh) == 0 {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("plugin zip has no %s directory", blamelyJetBrainsDirGlob)
	}
	if err := os.Mkdir(oldDir, 0o755); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}

	type move struct{ from, to string }
	var moves []move
	installed, _ := filepath.Glob(filepath.Join(pluginsDir, blamelyJetBrainsDirGlob))
	for _, p := range installed {
		moves = append(moves, move{p, filepath.Join(oldDir, filepath.Base(p))})
	}
	for _, p := range fresh {
		moves = append(moves, move{p, filepath.Join(pluginsDir, filepath.Base(p))})
	}
	for i, m := range moves {
		err := renamePluginDir(m.from, m.to)
		if err == nil {
			continue
		}
		var undoErr error
		for i--; i >= 0; i-- {
			undoErr = errors.Join(undoErr, renamePluginDir(moves[i].to, moves[i].from))
		}
		if undoErr != nil {
			// The old version now exists only in staging: keep it, the next run
			// puts it back (recoverPluginStaging).
			return fmt.Errorf("could not replace the plugin (%w) or put the old version back (%v) — close %s and run the install again to repair it", err, undoErr, label)
		}
		_ = os.RemoveAll(staging)
		return fmt.Errorf("could not replace the plugin, nothing was changed — close %s and run the install again: %w", label, err)
	}

	// The new version is live. Rename old/ first so that, should deleting it stop
	// halfway, the remains can't be mistaken for a version worth restoring.
	_ = os.Rename(oldDir, filepath.Join(staging, "trash"))
	_ = os.RemoveAll(staging) // what can't be deleted now goes on the next run
	return nil
}

func pluginStagingDirs(pluginsDir string) []string {
	matches, _ := filepath.Glob(filepath.Join(pluginsDir, pluginStagingPrefix+"*"))
	return matches
}

// recoverPluginStaging clears what an earlier replacement left behind. If that run
// was cut off mid-swap, no plugin is installed and the old version sits in staging;
// it is put back first.
func recoverPluginStaging(pluginsDir string) {
	for _, staging := range pluginStagingDirs(pluginsDir) {
		var err error
		if !hasJetBrainsPlugin(pluginsDir) {
			old, _ := filepath.Glob(filepath.Join(staging, "old", blamelyJetBrainsDirGlob))
			for _, p := range old {
				err = errors.Join(err, renamePluginDir(p, filepath.Join(pluginsDir, filepath.Base(p))))
			}
		}
		if err == nil {
			_ = os.RemoveAll(staging)
		}
	}
}

// osRename is a variable so tests can simulate a locked directory on any OS.
var osRename = os.Rename

// renamePluginDir renames a directory, retrying for up to 2 seconds while Windows
// reports it in use: an antivirus scan briefly holds files that were just written.
func renamePluginDir(from, to string) error {
	for attempt := 0; ; attempt++ {
		err := osRename(from, to)
		if err == nil || attempt == 10 || !ideRunningLockErr(err) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// replaceWithCloseRetry runs replaceJetBrainsPlugin. When it fails because the IDE
// is open and we have an interactive terminal, ask the user to close the IDE and
// retry; otherwise return the error.
//
// prompt=false never asks. The setup wizard needs that: it runs us in a HIDDEN
// console, whose stdin still looks interactive, so a prompt nobody can see would
// hang the wizard forever.
func replaceWithCloseRetry(zipPath, pluginsDir, label string, prompt bool) error {
	var reader *bufio.Reader
	for {
		err := replaceJetBrainsPlugin(zipPath, pluginsDir, label)
		if err == nil {
			return nil
		}
		if !prompt || !ideRunningLockErr(err) || !stdinInteractive() {
			return err
		}
		if reader == nil {
			reader = bufio.NewReader(os.Stdin)
		}
		fmt.Printf("\n  %s is open, so Windows won't let us replace its plugin files.\n", label)
		fmt.Printf("  Close %s completely, then press Enter to retry (or type 'n' to skip): ", label)
		line, rerr := reader.ReadString('\n')
		if rerr != nil {
			// Nothing left to read: stdin was closed, or it is the null device,
			// which Windows reports as a character device so stdinInteractive
			// cannot tell it apart from a console. Without this the empty line
			// matches no case and the loop reprints the prompt forever.
			return err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "n", "no", "s", "skip":
			return err
		}
		// anything else (Enter / y) → loop and retry
	}
}

// ideRunningLockErr reports whether err is the Windows "file is in use by a
// running process" family — the signal that the JetBrains IDE is still open and
// holding its plugin JARs. Matched by ERROR CODE (not the OS-localized message,
// which varies by system language). Windows-only: the same numeric codes mean
// unrelated things on Unix, where a running IDE doesn't lock its plugin files.
func ideRunningLockErr(err error) bool {
	if runtime.GOOS != "windows" || err == nil {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch uintptr(errno) {
		case 1224, // ERROR_USER_MAPPED_FILE
			32, // ERROR_SHARING_VIOLATION
			33, // ERROR_LOCK_VIOLATION
			5:  // ERROR_ACCESS_DENIED
			return true
		}
	}
	return false
}

// stdinInteractive reports whether stdin is a real terminal we can prompt on (a
// char device). False under `curl | bash` / non-interactive runs, where we must
// not block on input.
func stdinInteractive() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func writeZipEntry(f *zip.File, dest string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode())
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, rc); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
