package auth

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// OpenBrowser attempts to open targetURL in the user's default web browser
// using standard platform launchers without spawning a shell.
func OpenBrowser(targetURL string) error {
	u, err := url.Parse(targetURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if scheme == "http" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		return fmt.Errorf("insecure http URL rejected for browser launch: %s", targetURL)
	}

	if b := strings.TrimSpace(os.Getenv("BROWSER")); b != "" {
		cmd := exec.Command(b, targetURL)
		if err := cmd.Start(); err == nil {
			go func() {
				_ = cmd.Wait()
			}()
			return nil
		}
	}

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default: // linux, freebsd, etc.
		cmd = exec.Command("xdg-open", targetURL)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launch browser: %w", err)
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
