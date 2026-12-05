package app

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultReleaseAPI = "https://api.github.com/repos/grunclepug/tend/releases/latest"
	maxSelfUpdateSize = 64 << 20
)

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func (g *ghRelease) assetURL(name string) (string, error) {
	for _, a := range g.Assets {
		if a.Name == name {
			return a.URL, nil
		}
	}
	return "", fmt.Errorf("release %s does not contain asset %s", g.TagName, name)
}

func newHTTPSClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{
		Transport: t,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("refusing redirect to non-HTTPS URL %s", req.URL)
			}
			return nil
		},
	}
}

func fetchHTTPS(ctx context.Context, client *http.Client, rawURL string, allowHTTP bool) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if !allowHTTP && u.Scheme != "https" {
		return nil, fmt.Errorf("refusing non-HTTPS URL %s", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "tend-selfupdate")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", rawURL, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSelfUpdateSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSelfUpdateSize {
		return nil, fmt.Errorf("%s: response exceeds %d bytes", rawURL, maxSelfUpdateSize)
	}
	return data, nil
}

func parseSemver(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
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

func isNewerVersion(haveStr, wantStr string) bool {
	have, ok1 := parseSemver(haveStr)
	want, ok2 := parseSemver(wantStr)
	if !ok1 || !ok2 {
		return false
	}
	for i := range have {
		if want[i] != have[i] {
			return want[i] > have[i]
		}
	}
	return false
}

func lookupChecksum(sums []byte, filename string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		if strings.TrimPrefix(f[1], "*") == filename {
			if len(f[0]) != 64 {
				return "", fmt.Errorf("invalid sha256 digest length for %s", filename)
			}
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("no checksum found for %s in SHA256SUMS", filename)
}

// updateCmd performs a checksum-verified self-update of /usr/local/bin/tend.
// It is intentionally interactive/manual sudo only and is NEVER listed in NOPASSWD sudoers.
func (r *runner) updateCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var yes, dry bool
	fs.BoolVar(&yes, "y", false, "")
	fs.BoolVar(&dry, "n", false, "")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(r.stderr, "tend update: takes no arguments")
		return exitFail
	}
	if _, ok := parseSemver(r.env.Version); !ok {
		fmt.Fprintf(r.stderr, "tend update: version %q is not a release build; rebuild from source instead\n", r.env.Version)
		return exitFail
	}
	tendBin, managedByPkg, _, binErr := r.resolveTendBin()
	if managedByPkg {
		fmt.Fprintf(r.stderr, "tend update: %s is package-managed; update it via your package manager or arcus instead\n", BinPathUsr)
		return exitFail
	}
	if binErr != nil || tendBin == "" {
		fmt.Fprintf(r.stderr, "tend update: self-update is only supported for standalone installs at %s (%v)\n", BinPathUsrLocal, binErr)
		return exitFail
	}

	uCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	apiURL := defaultReleaseAPI
	client := newHTTPSClient()
	raw, err := fetchHTTPS(uCtx, client, apiURL, false)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: fetch release: %v\n", err)
		return exitFail
	}
	var rel ghRelease
	if err := json.Unmarshal(raw, &rel); err != nil {
		fmt.Fprintf(r.stderr, "tend update: decode release: %v\n", err)
		return exitFail
	}
	wantVer := strings.TrimPrefix(rel.TagName, "v")
	if !isNewerVersion(r.env.Version, wantVer) {
		fmt.Fprintf(r.stdout, "tend %s is up to date.\n", r.env.Version)
		return exitOK
	}

	assetName := fmt.Sprintf("tend-%s-%s", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(r.stdout, "Update %s from %s to %s (%s).\n", tendBin, r.env.Version, wantVer, assetName)
	if dry {
		return exitOK
	}
	if !yes {
		if !r.env.TTY {
			fmt.Fprintln(r.stderr, "tend update: interactive confirmation required (pass -y to confirm)")
			return exitFail
		}
		fmt.Fprint(r.stdout, "Proceed? [y/N] ")
		line, _ := bufio.NewReader(r.env.Stdin).ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			fmt.Fprintln(r.stderr, "tend update: aborted")
			return exitFail
		}
	}

	sumsURL, err := rel.assetURL("SHA256SUMS")
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	binURL, err := rel.assetURL(assetName)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	sumsData, err := fetchHTTPS(uCtx, client, sumsURL, false)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: fetch SHA256SUMS: %v\n", err)
		return exitFail
	}
	wantSum, err := lookupChecksum(sumsData, assetName)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: %v\n", err)
		return exitFail
	}
	binData, err := fetchHTTPS(uCtx, client, binURL, false)
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: fetch %s: %v\n", assetName, err)
		return exitFail
	}
	got := sha256.Sum256(binData)
	gotHex := hex.EncodeToString(got[:])
	if gotHex != wantSum {
		fmt.Fprintf(r.stderr, "tend update: checksum mismatch for %s (got %s, want %s)\n", assetName, gotHex, wantSum)
		return exitFail
	}

	tmpDir, err := os.MkdirTemp("", "tend-update-*")
	if err != nil {
		fmt.Fprintf(r.stderr, "tend update: temp dir: %v\n", err)
		return exitFail
	}
	defer os.RemoveAll(tmpDir)
	tmpBin := filepath.Join(tmpDir, "tend")
	if err := os.WriteFile(tmpBin, binData, 0o755); err != nil {
		fmt.Fprintf(r.stderr, "tend update: write temp binary: %v\n", err)
		return exitFail
	}

	if err := r.runTTY("sudo", []string{"install", "-m", "0755", "-o", "root", "-g", "root", tmpBin, tendBin}); err != nil {
		fmt.Fprintf(r.stderr, "tend update: install failed: %v\n", err)
		return exitFail
	}
	fmt.Fprintf(r.stdout, "Updated %s to %s.\n", tendBin, wantVer)
	return exitOK
}
