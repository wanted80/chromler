package vpn

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
	"golang.org/x/sys/unix"
)

// Setup is only used in the network-isolated setup container.
func Setup(cfg config.Config, action string) error {
	return setupFromMounts(cfg, action, "")
}

func setupFromMounts(cfg config.Config, action, root string) error {
	dir := os.Getenv("CHROMLER_DEPLOYMENT_DIR")
	actual, e1 := os.Stat(root + "/run/chromler-deployment/compose.yaml")
	claimed, e2 := os.Stat(root + "/run/chromler-deployment/claimed-compose.yaml")
	if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\r\n\x00") || e1 != nil || e2 != nil || !os.SameFile(actual, claimed) {
		return errors.New("run Compose from the deployment directory or set CHROMLER_DEPLOYMENT_DIR to its physical path")
	}
	return setup(cfg, action, root, filepath.Clean(dir), os.Getenv("CHROMLER_ADOPT_LEGACY") == "1")
}

func reserve(root, owner string, adopt, dryRun bool) error {
	file := root + "/app/state/.deployment-owner.json"
	data, err := os.ReadFile(file)
	if err == nil {
		var current string
		if json.Unmarshal(data, &current) != nil || current != owner {
			return errors.New("retained volumes belong to a different deployment directory; use a distinct Compose project name")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !adopt {
		for _, dir := range []string{"app/state", "browser-config", "http-config", "browser-control", "browser-status", "http-status"} {
			entries, err := os.ReadDir(root + "/" + dir)
			if err != nil {
				return err
			}
			if len(entries) > 0 {
				return errors.New("retained volumes have no recorded owner; verify the original deployment and run chromler validate")
			}
		}
	}
	if dryRun {
		return nil
	}
	return model.WriteAtomic(file, owner)
}

func runtimePermissions(path string, mode os.FileMode) error {
	if os.Geteuid() == 0 {
		if err := os.Chown(path, 1000, 1000); err != nil {
			return err
		}
	}
	return os.Chmod(path, mode)
}

func controlKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if !validHash.MatchString(key) {
		return "", errors.New("invalid browser control credential")
	}
	return key, nil
}

func runtimeDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return runtimePermissions(dir, 0700)
}

func createControl(path, key string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(key)
	return errors.Join(err, f.Close())
}

func ensureControl(root, key string) (string, error) {
	dir := root + "/browser-control"
	if err := runtimeDirectory(dir); err != nil {
		return "", err
	}
	path := dir + "/key"
	if key == "" {
		var bytes [32]byte
		rand.Read(bytes[:])
		key = hex.EncodeToString(bytes[:])
		if err := createControl(path, key); err != nil {
			return "", err
		}
	}
	return key, runtimePermissions(path, 0600)
}

func setupLock(cfg config.Config, root string) (*os.File, error) {
	dir := root + "/browser-config"
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return lockVolume(dir, cfg.Setup)
}

func lockVolume(dir string, timing config.Setup) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(ms(timing.LockTimeoutMs))
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || !time.Now().Before(deadline) {
			f.Close()
			return nil, errors.New("cannot acquire shared VPN setup lock")
		}
		time.Sleep(min(ms(timing.LockPollIntervalMs), time.Until(deadline)))
	}
}

func setup(cfg config.Config, action, root, owner string, adopt bool) error {
	dry := strings.HasPrefix(action, "validate")
	pair := action == "offline-both" || action == "validate-both"
	pools := map[string]config.VPN{"browser": cfg.VPNs.Browser, "http": cfg.VPNs.HTTP}
	var roles []string
	var release string
	switch action {
	case "browser", "validate-browser", "http", "validate-http":
		roles = []string{strings.TrimPrefix(action, "validate-")}
	case "disable-browser", "disable-http", "validate-disable-http", "validate-disable-browser":
		release = strings.TrimPrefix(strings.TrimPrefix(action, "validate-"), "disable-")
		if pools[release].Enabled {
			return fmt.Errorf("disable the %s VPN before releasing its pool", release)
		}
	case "validate", "validate-both", "offline-both":
		for _, role := range []string{"browser", "http"} {
			if pair || pools[role].Enabled {
				roles = append(roles, role)
			}
		}
	default:
		return errors.New("unknown VPN setup action")
	}
	next := map[string]prepared{}
	for _, role := range roles {
		v := pools[role]
		if !v.Enabled {
			return fmt.Errorf("vpns.%s.enabled must be true", role)
		}
		data, err := os.ReadFile(root + "/run/secrets/" + role + ".conf")
		if err != nil {
			return fmt.Errorf("cannot read %s VPN secret mount", role)
		}
		next[role], err = prepare(v, data)
		if err != nil {
			return err
		}
	}
	if len(roles) == 2 {
		if err := independent(next["browser"].applied, next["http"].applied); err != nil {
			return err
		}
	}
	lock, err := setupLock(cfg, root)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := reserve(root, owner, adopt, action == "validate-both"); err != nil {
		return err
	}
	if release != "" {
		if dry {
			return nil
		}
		return releasePool(root, release)
	}
	var key string
	_, browser := next["browser"]
	if browser {
		key, err = controlKey(root + "/browser-control/key")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Except during a coordinated swap, honor both the running and staged peer pool.
	if !pair {
		for _, role := range roles {
			other := "http"
			if role == "http" {
				other = "browser"
			}
			if action == "validate" && !pools[other].Enabled {
				continue
			}
			for _, suffix := range []string{"-status/applied.json", "-config/staged.json"} {
				data, err := os.ReadFile(root + "/" + other + suffix)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				a, err := parseApplied(data)
				if err != nil {
					return err
				}
				if err := independent(next[role].applied, a); err != nil {
					return err
				}
			}
		}
	}
	if dry {
		return nil
	}
	if _, ok := next["http"]; ok {
		if err := runtimeDirectory(root + "/http-health"); err != nil {
			return err
		}
	}
	if browser {
		key, err = ensureControl(root, key)
		if err != nil {
			return err
		}
	}
	// Never allow a partial swap to start.
	for _, role := range roles {
		if err := remove(root + "/" + role + "-config/ready"); err != nil {
			return err
		}
	}
	for _, role := range roles {
		if err := stage(root, role, pools[role], next[role], key); err != nil {
			return err
		}
	}
	return markReady(root, roles)
}

func markReady(root string, roles []string) error {
	var marked []string
	for _, role := range roles {
		path := root + "/" + role + "-config/ready"
		if err := publishFile(path, "validated\n"); err != nil {
			// A partial ready set must not start one side of a failed pool swap.
			for _, previous := range marked {
				err = errors.Join(err, remove(previous))
			}
			return err
		}
		marked = append(marked, path)
	}
	return nil
}
