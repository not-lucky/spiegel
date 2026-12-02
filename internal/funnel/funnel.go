// Package funnel provides Tailscale Funnel lifecycle management,
// OS clipboard/notification helpers, and compact ANSI QR rendering.
package funnel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Start launches `tailscale funnel --bg` for the given local port and optional path prefix,
// and infers the public https://<dnsname><funnelPath> URL from `tailscale status --json`.
func Start(ctx context.Context, port int, funnelPath string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	args := []string{"funnel", "--bg"}
	if funnelPath != "" && funnelPath != "/" {
		args = append(args, "--set-path", funnelPath)
	}
	args = append(args, strconv.Itoa(port))

	cmd := exec.CommandContext(cctx, "tailscale", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("tailscale funnel failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	pubURL, _ := InferPublicURL(cctx, funnelPath)
	return pubURL, nil
}

// Stop tears down `tailscale funnel` for the given port/path.
func Stop(port int, funnelPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := []string{"funnel"}
	if funnelPath != "" && funnelPath != "/" {
		args = append(args, "--set-path", funnelPath)
	}
	args = append(args, strconv.Itoa(port), "off")
	_ = exec.CommandContext(ctx, "tailscale", args...).Run()
}

// InferPublicURL queries `tailscale status --json` for Self.DNSName.
func InferPublicURL(ctx context.Context, funnelPath string) (string, error) {
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return "", err
	}
	var st struct {
		Self struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return "", err
	}
	dns := strings.TrimRight(st.Self.DNSName, ".")
	if dns == "" {
		return "", fmt.Errorf("tailscale Self.DNSName empty")
	}
	u := "https://" + dns
	if funnelPath != "" && funnelPath != "/" {
		u += funnelPath
	}
	return u, nil
}

// CheckTailscale verifies whether the tailscale CLI is installed and reachable.
func CheckTailscale() (bool, string) {
	path, err := exec.LookPath("tailscale")
	if err != nil {
		return false, "tailscale binary not found in PATH"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, path, "status").Run(); err != nil {
		return false, "tailscale daemon not running or not logged in"
	}
	return true, "tailscale ready (" + path + ")"
}

// CopyToClipboard copies text using pbcopy, wl-copy, xclip, or xsel.
func CopyToClipboard(text string) error {
	candidates := [][]string{
		{"pbcopy"},
		{"wl-copy"},
		{"xclip", "-selection", "clipboard"},
		{"xsel", "--clipboard", "--input"},
	}
	for _, c := range candidates {
		if bin, err := exec.LookPath(c[0]); err == nil {
			cmd := exec.Command(bin, c[1:]...)
			cmd.Stdin = strings.NewReader(text)
			if err := cmd.Run(); err == nil {
				return nil
			}
		}
	}
	return fmt.Errorf("no clipboard helper found (pbcopy, wl-copy, xclip, xsel)")
}

// Notify sends a non-blocking OS desktop notification if a helper is available.
func Notify(title, msg string) {
	go func() {
		if bin, err := exec.LookPath("notify-send"); err == nil {
			_ = exec.Command(bin, title, msg).Run()
			return
		}
		if bin, err := exec.LookPath("osascript"); err == nil {
			script := fmt.Sprintf(`display notification %q with title %q`, msg, title)
			_ = exec.Command(bin, "-e", script).Run()
		}
	}()
}

// OpenBrowser launches the system default browser for url (best-effort, non-blocking).
func OpenBrowser(url string) error {
	for _, cmd := range []string{"open", "xdg-open"} {
		if bin, err := exec.LookPath(cmd); err == nil {
			return exec.Command(bin, url).Start()
		}
	}
	return fmt.Errorf("no browser opener found (open, xdg-open)")
}

// RenderCompactMatrix renders a compact ANSI half-block visual identifier for --qr.
func RenderCompactMatrix(payload string) string {
	const size = 15
	var grid [size][size]bool
	// Finder patterns in 3 corners
	drawFinder := func(r0, c0 int) {
		for r := range 5 {
			for c := range 5 {
				on := r == 0 || r == 4 || c == 0 || c == 4 || (r == 2 && c == 2)
				grid[r0+r][c0+c] = on
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, size-5)
	drawFinder(size-5, 0)

	// Deterministic data bits from SHA-256 of payload
	sum := sha256.Sum256([]byte(payload))
	bitIdx := 0
	for r := range size {
		for c := range size {
			inFinder := (r < 6 && c < 6) || (r < 6 && c >= size-6) || (r >= size-6 && c < 6)
			if inFinder {
				continue
			}
			b := sum[(bitIdx/8)%len(sum)]
			grid[r][c] = (b>>(uint(bitIdx%8)))&1 == 1
			bitIdx++
		}
	}

	var buf bytes.Buffer
	for r := 0; r < size; r += 2 {
		buf.WriteString("  ")
		for c := range size {
			top := grid[r][c]
			bot := r+1 < size && grid[r+1][c]
			switch {
			case top && bot:
				buf.WriteString("█")
			case top && !bot:
				buf.WriteString("▀")
			case !top && bot:
				buf.WriteString("▄")
			default:
				buf.WriteString(" ")
			}
		}
		buf.WriteByte('\n')
	}
	return buf.String()
}
