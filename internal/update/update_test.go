package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseAndCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.1.0", "0.1.0", 0},
		{"v0.2.0", "v0.1.9", 1},
		{"1.0.0", "v1.0.1", -1},
		{"v1.2.3-4-gabc", "v1.2.3", 0},
		{"v0.10.0", "v0.9.0", 1},
	}
	for _, c := range cases {
		a, ok1 := ParseVersion(c.a)
		b, ok2 := ParseVersion(c.b)
		if !ok1 || !ok2 {
			t.Fatalf("parse %q %q", c.a, c.b)
		}
		if got := Compare(a, b); got != c.want {
			t.Errorf("Compare(%s,%s)=%d want %d", c.a, c.b, got, c.want)
		}
	}
	for _, bad := range []string{"dev", "", "1.2", "a.b.c", "abc1234"} {
		if _, ok := ParseVersion(bad); ok {
			t.Errorf("ParseVersion(%q) should fail", bad)
		}
	}
}

func TestAssetName(t *testing.T) {
	if AssetName("linux", "amd64") != "ssh-turbo_linux_amd64" || AssetName("windows", "amd64") != "ssh-turbo_windows_amd64.exe" {
		t.Error("asset names")
	}
}

func TestParseChecksums(t *testing.T) {
	got := ParseChecksums(strings.NewReader("ABC123  ssh-turbo_linux_amd64\nff *ssh-turbo_darwin_arm64\n\nbogus\n"))
	if got["ssh-turbo_linux_amd64"] != "abc123" || got["ssh-turbo_darwin_arm64"] != "ff" || len(got) != 2 {
		t.Errorf("%v", got)
	}
}

type fakeRelease struct {
	srv      *httptest.Server
	binary   []byte
	badSum   bool
	noSums   bool
	tag      string
	hitCount int
}

func newFake(t *testing.T, tag string, binary []byte) *fakeRelease {
	f := &fakeRelease{binary: binary, tag: tag}
	mux := http.NewServeMux()
	name := AssetName(runtime.GOOS, runtime.GOARCH)
	mux.HandleFunc("/release", func(w http.ResponseWriter, r *http.Request) {
		f.hitCount++
		if r.Header.Get("User-Agent") == "" {
			t.Error("missing User-Agent")
		}
		assets := fmt.Sprintf(`{"name":%q,"browser_download_url":"%s/bin"}`, name, f.srv.URL)
		if !f.noSums {
			assets += fmt.Sprintf(`,{"name":"checksums.txt","browser_download_url":"%s/sums"}`, f.srv.URL)
		}
		fmt.Fprintf(w, `{"tag_name":%q,"assets":[%s]}`, f.tag, assets)
	})
	mux.HandleFunc("/bin", func(w http.ResponseWriter, r *http.Request) { w.Write(f.binary) })
	mux.HandleFunc("/sums", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256(f.binary)
		hexSum := hex.EncodeToString(sum[:])
		if f.badSum {
			hexSum = strings.Repeat("0", 64)
		}
		fmt.Fprintf(w, "%s  %s\n%s  other_file\n", hexSum, name, strings.Repeat("1", 64))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func fakeExe(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "ssh-turbo")
	if err := os.WriteFile(p, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func run(f *fakeRelease, exe, cur string, quiet, check bool) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(context.Background(), Options{
		CurrentVersion: cur, ReleaseURL: f.srv.URL + "/release", ExecPath: exe,
		Quiet: quiet, CheckOnly: check, Out: &out, Err: &errb,
	})
	return code, out.String(), errb.String()
}

func TestRunUpdatesBinaryAtomically(t *testing.T) {
	f := newFake(t, "v0.2.0", []byte("new-binary-content"))
	exe := fakeExe(t)
	code, out, errOut := run(f, exe, "v0.1.0", false, false)
	if code != 0 || errOut != "" || !strings.Contains(out, "actualizado: v0.1.0 -> v0.2.0") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errOut)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "new-binary-content" {
		t.Errorf("binary not replaced: %q", got)
	}
	if st, _ := os.Stat(exe); runtime.GOOS != "windows" && st.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", st.Mode())
	}
	entries, _ := os.ReadDir(filepath.Dir(exe))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ssh-turbo-update-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
}

func TestRunFollowsSymlinkedExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	f := newFake(t, "v0.2.0", []byte("new"))
	real := fakeExe(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if code, _, e := run(f, link, "0.1.0", true, false); code != 0 {
		t.Fatalf("code %d %s", code, e)
	}
	if got, _ := os.ReadFile(real); string(got) != "new" {
		t.Errorf("target not updated: %q", got)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink was replaced")
	}
}

func TestRunUpToDateAndCheckOnly(t *testing.T) {
	f := newFake(t, "v0.1.0", []byte("same"))
	exe := fakeExe(t)
	code, out, _ := run(f, exe, "v0.1.0", false, false)
	if code != 0 || !strings.Contains(out, "ya está al día") {
		t.Errorf("up to date: %d %q", code, out)
	}
	if code, out, _ = run(f, exe, "v0.2.0", false, false); code != 0 || !strings.Contains(out, "ya está al día") {
		t.Errorf("no downgrade: %d %q", code, out)
	}
	if code, out, _ = run(f, exe, "v0.1.0", true, false); code != 0 || out != "" {
		t.Errorf("quiet: %d %q", code, out)
	}

	f2 := newFake(t, "v0.3.0", []byte("newer"))
	code, out, _ = run(f2, exe, "v0.1.0", false, true)
	if code != 0 || !strings.Contains(out, "Nueva versión disponible: v0.1.0 -> v0.3.0") {
		t.Errorf("check: %d %q", code, out)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old-binary" {
		t.Error("--check must not modify the binary")
	}
}

func TestRunRejectsBadChecksum(t *testing.T) {
	f := newFake(t, "v0.2.0", []byte("tampered"))
	f.badSum = true
	exe := fakeExe(t)
	code, _, errOut := run(f, exe, "v0.1.0", true, false)
	if code != 1 || !strings.Contains(errOut, "sha256 no coincide") {
		t.Fatalf("code=%d err=%q", code, errOut)
	}
	if got, _ := os.ReadFile(exe); string(got) != "old-binary" {
		t.Error("binary must stay untouched")
	}
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Errorf("temp file left behind: %v", entries)
	}
}

func TestRunMissingChecksumsAndAsset(t *testing.T) {
	f := newFake(t, "v0.2.0", []byte("x"))
	f.noSums = true
	if code, _, e := run(f, fakeExe(t), "v0.1.0", true, false); code != 1 || !strings.Contains(e, "checksums.txt") {
		t.Errorf("no checksums: %d %q", code, e)
	}
	var out, errb bytes.Buffer
	f.noSums = false
	code := Run(context.Background(), Options{CurrentVersion: "v0.1.0", ReleaseURL: f.srv.URL + "/release", GOOS: "plan9", GOARCH: "mips", ExecPath: fakeExe(t), Out: &out, Err: &errb})
	if code != 1 || !strings.Contains(errb.String(), "ssh-turbo_plan9_mips") {
		t.Errorf("missing asset: %d %q", code, errb.String())
	}
}

func TestRunRefusesDevBuild(t *testing.T) {
	f := newFake(t, "v9.9.9", []byte("x"))
	for _, v := range []string{"dev", "abc1234"} {
		code, _, errOut := run(f, fakeExe(t), v, true, false)
		if code != 1 || !strings.Contains(errOut, "compilación es de desarrollo") {
			t.Errorf("%s: %d %q", v, code, errOut)
		}
	}
	if f.hitCount != 0 {
		t.Error("dev build must not hit the network")
	}
}

func TestRunNetworkAndEnvOverride(t *testing.T) {
	var out, errb bytes.Buffer
	code := Run(context.Background(), Options{CurrentVersion: "v0.1.0", ReleaseURL: "http://127.0.0.1:1/x", Out: &out, Err: &errb})
	if code != 1 || !strings.Contains(errb.String(), "Error consultando la última release") {
		t.Errorf("network: %d %q", code, errb.String())
	}
	f := newFake(t, "v0.1.0", []byte("x"))
	t.Setenv(ReleaseURLEnv, f.srv.URL+"/release")
	out.Reset()
	code = Run(context.Background(), Options{CurrentVersion: "v0.1.0", Out: &out, Err: &errb})
	if code != 0 || f.hitCount != 1 {
		t.Errorf("env override: code=%d hits=%d", code, f.hitCount)
	}
}
