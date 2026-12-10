// Package update implements the self-update flow: query the latest GitHub
// release, verify the sha256 of the platform binary against checksums.txt and
// atomically replace the running executable.
package update

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// DefaultReleaseURL is the GitHub API endpoint for the latest release.
const DefaultReleaseURL = "https://api.github.com/repos/jfrmorales/ssh-turbo/releases/latest"

// ReleaseURLEnv overrides the release endpoint (mirrors, tests).
const ReleaseURLEnv = "SSH_TURBO_RELEASE_URL"

const maxBinarySize = 256 << 20

// ErrDevBuild is returned when the running binary was built from source.
var ErrDevBuild = errors.New(`esta compilación es de desarrollo (version "dev", compilada desde el código fuente) y no puede autoactualizarse; reinstala con install.sh o recompila con make build`)

// Asset is a downloadable release file.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// Release is the subset of the GitHub release payload that is needed.
type Release struct {
	Tag    string  `json:"tag_name"`
	Assets []Asset `json:"assets"`
}

// Options configures a run. Zero values pick sensible defaults.
type Options struct {
	CurrentVersion string
	ReleaseURL     string
	GOOS, GOARCH   string
	ExecPath       string
	Client         *http.Client
	Quiet          bool
	CheckOnly      bool
	Out, Err       io.Writer
}

func (o *Options) defaults() {
	if o.ReleaseURL == "" {
		o.ReleaseURL = os.Getenv(ReleaseURLEnv)
	}
	if o.ReleaseURL == "" {
		o.ReleaseURL = DefaultReleaseURL
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.GOARCH == "" {
		o.GOARCH = runtime.GOARCH
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 5 * time.Minute}
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Err == nil {
		o.Err = io.Discard
	}
}

// AssetName returns the release asset name for a platform.
func AssetName(goos, goarch string) string {
	n := fmt.Sprintf("ssh-turbo_%s_%s", goos, goarch)
	if goos == "windows" {
		n += ".exe"
	}
	return n
}

// ParseVersion parses vX.Y.Z (suffixes after - or + are ignored).
func ParseVersion(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// Compare returns -1, 0 or 1 comparing semantic versions a and b.
func Compare(a, b [3]int) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}

func get(ctx context.Context, c *http.Client, url, version string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ssh-turbo/"+version)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return resp, nil
}

// FetchLatest queries the latest release metadata.
func FetchLatest(ctx context.Context, o Options) (Release, error) {
	o.defaults()
	resp, err := get(ctx, o.Client, o.ReleaseURL, o.CurrentVersion)
	if err != nil {
		return Release{}, err
	}
	defer resp.Body.Close()
	var rel Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return Release{}, fmt.Errorf("respuesta de release no válida: %w", err)
	}
	if rel.Tag == "" {
		return Release{}, errors.New("la release no tiene tag_name")
	}
	return rel, nil
}

func findAsset(rel Release, name string) (Asset, bool) {
	for _, a := range rel.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return Asset{}, false
}

// ParseChecksums reads sha256sum-formatted text into name -> hex digest.
func ParseChecksums(r io.Reader) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		out[strings.TrimPrefix(fields[len(fields)-1], "*")] = strings.ToLower(fields[0])
	}
	return out
}

func fetchChecksum(ctx context.Context, o Options, rel Release, assetName string) (string, error) {
	cs, ok := findAsset(rel, "checksums.txt")
	if !ok {
		return "", errors.New("la release no incluye checksums.txt")
	}
	resp, err := get(ctx, o.Client, cs.URL, o.CurrentVersion)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	sums := ParseChecksums(io.LimitReader(resp.Body, 1<<20))
	want, ok := sums[assetName]
	if !ok {
		return "", fmt.Errorf("checksums.txt no contiene %s", assetName)
	}
	return want, nil
}

// Apply downloads asset, verifies its sha256 and atomically replaces execPath.
func Apply(ctx context.Context, o Options, asset Asset, wantSum, execPath string) error {
	o.defaults()
	target, err := filepath.EvalSymlinks(execPath)
	if err != nil {
		target = execPath
	}
	dir := filepath.Dir(target)

	resp, err := get(ctx, o.Client, asset.URL, o.CurrentVersion)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	tmp, err := os.CreateTemp(dir, ".ssh-turbo-update-*")
	if err != nil {
		return fmt.Errorf("no se puede escribir en %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpName) }

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxBinarySize+1))
	if err != nil {
		cleanup()
		return fmt.Errorf("descarga interrumpida: %w", err)
	}
	if n > maxBinarySize {
		cleanup()
		return errors.New("el binario descargado supera el tamaño máximo permitido")
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(wantSum) {
		cleanup()
		return fmt.Errorf("sha256 no coincide para %s: esperado %s, obtenido %s", asset.Name, wantSum, got)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		_ = os.Remove(tmpName)
		return err
	}

	if runtime.GOOS == "windows" {
		// A running .exe cannot be overwritten but can be renamed away.
		old := target + ".old"
		_ = os.Remove(old)
		if err := os.Rename(target, old); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, target); err != nil {
			_ = os.Rename(old, target)
			_ = os.Remove(tmpName)
			return err
		}
		return nil
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// Run executes the update flow and returns the process exit code.
func Run(ctx context.Context, o Options) int {
	o.defaults()
	say := func(format string, a ...any) {
		if !o.Quiet {
			fmt.Fprintf(o.Out, format+"\n", a...)
		}
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(o.Err, format+"\n", a...)
		return 1
	}

	cur, curOK := ParseVersion(o.CurrentVersion)
	if o.CurrentVersion == "dev" || !curOK {
		return fail("%v", ErrDevBuild)
	}

	rel, err := FetchLatest(ctx, o)
	if err != nil {
		return fail("Error consultando la última release: %v", err)
	}
	latest, ok := ParseVersion(rel.Tag)
	if !ok {
		return fail("Tag de release no válido: %q", rel.Tag)
	}
	if Compare(latest, cur) <= 0 {
		say("ssh-turbo ya está al día (%s).", o.CurrentVersion)
		return 0
	}
	if o.CheckOnly {
		say("Nueva versión disponible: %s -> %s", o.CurrentVersion, rel.Tag)
		return 0
	}

	name := AssetName(o.GOOS, o.GOARCH)
	asset, ok := findAsset(rel, name)
	if !ok {
		return fail("La release %s no incluye %s", rel.Tag, name)
	}
	want, err := fetchChecksum(ctx, o, rel, name)
	if err != nil {
		return fail("Error obteniendo checksum: %v", err)
	}
	exe := o.ExecPath
	if exe == "" {
		if exe, err = os.Executable(); err != nil {
			return fail("No se pudo localizar el ejecutable: %v", err)
		}
	}
	if err := Apply(ctx, o, asset, want, exe); err != nil {
		return fail("Error actualizando: %v", err)
	}
	say("ssh-turbo actualizado: %s -> %s", o.CurrentVersion, rel.Tag)
	return 0
}
