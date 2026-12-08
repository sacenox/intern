package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

func defaultTokenPath(configPath string) string {
	if strings.TrimSpace(configPath) != "" {
		return filepath.Join(filepath.Dir(configPath), "token")
	}
	return filepath.Join(configDir(), "token")
}

func (c Config) resolveToken() (string, error) {
	if tok := strings.TrimSpace(c.Token); tok != "" {
		return tok, nil
	}
	if strings.TrimSpace(c.TokenFile) == "" {
		return "", nil
	}
	return readTokenFile(c.TokenFile)
}

func readTokenFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("stat token file %s: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("token file %s is a directory", path)
	}
	perm := info.Mode().Perm()
	if perm&0o077 != 0 {
		return "", fmt.Errorf("token file %s has insecure permissions %04o; run chmod 600 %s", path, perm, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token file %s: %w", path, err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func writeTokenFile(path string, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("token is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create token dir %s: %w", dir, err)
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create token file %s: %w", path, err)
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write token file %s: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod token file %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close token file %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save token file %s: %w", path, err)
	}
	return nil
}

func removeTokenFile(path string) (bool, error) {
	err := os.Remove(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("remove token file %s: %w", path, err)
}

func readTokenPrompt(in *os.File, promptOut io.Writer, forceStdin bool) (string, error) {
	if !forceStdin && isTerminalFile(in) {
		fmt.Fprint(promptOut, "irvc bot token: ")
		token, err := readLineNoEcho(in)
		fmt.Fprintln(promptOut)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(token), nil
	}
	raw, err := io.ReadAll(io.LimitReader(in, 4096))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func isTerminalFile(f *os.File) bool {
	if f == nil {
		return false
	}
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&termios)))
	return errno == 0
}

func readLineNoEcho(f *os.File) (string, error) {
	var oldState syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&oldState)))
	if errno == 0 {
		newState := oldState
		newState.Lflag &^= syscall.ECHO
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&newState)))
		defer func() {
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&oldState)))
		}()
	}
	reader := bufio.NewReader(f)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func runLogin(cfg Config, fromStdin bool, noVerify bool) error {
	token, err := readTokenPrompt(os.Stdin, os.Stderr, fromStdin)
	if err != nil {
		return fmt.Errorf("read token: %w", err)
	}
	if token == "" {
		return errors.New("token is empty")
	}
	var user IrvcUser
	verified := false
	if !noVerify {
		if strings.TrimSpace(cfg.IrvcURL) == "" {
			return errors.New("irvc_url is required to verify token: set INTERN_IRVC_URL, --irvc-url, config.json, or pass --no-verify")
		}
		u, err := newIrvcClient(cfg.IrvcURL, token).Me()
		if err != nil {
			return fmt.Errorf("verify token against %s: %w", cfg.IrvcURL, err)
		}
		user = u
		verified = true
	}
	if err := writeTokenFile(cfg.TokenFile, token); err != nil {
		return err
	}
	if verified {
		fmt.Printf("logged in as @%s (saved to %s, mode 0600)\n", user.Username, cfg.TokenFile)
	} else {
		fmt.Printf("saved token to %s (mode 0600)\n", cfg.TokenFile)
	}
	return nil
}

func runLogout(cfg Config) error {
	removed, err := removeTokenFile(cfg.TokenFile)
	if err != nil {
		return err
	}
	if removed {
		fmt.Printf("removed token file %s\n", cfg.TokenFile)
	} else {
		fmt.Printf("no token file at %s\n", cfg.TokenFile)
	}
	return nil
}
