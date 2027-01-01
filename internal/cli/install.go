package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func (d deployment) preflight() (bool, error) {
	info, err := os.Lstat(d.dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, input("The deployment path must be a directory without a symlink.")
	}
	managed, err := d.managed()
	if err != nil {
		return false, err
	}
	if !managed {
		return false, requireEmpty(d.dir)
	}
	for _, group := range [][]string{bundle, records, {"config.jsonc"}} {
		for _, name := range group {
			if _, err := regular(d.path(name)); err != nil {
				return false, err
			}
		}
	}
	return managed, nil
}

func requireEmpty(path string) error {
	list, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	if len(list) > 0 {
		return input("Choose an empty directory or a managed Chromler deployment.")
	}
	return nil
}

func (d deployment) binDirectory(dir string, existing bool) (string, error) {
	var err error
	if dir == "" {
		if existing {
			dir, _, err = record(d.path(".chromler-bin"))
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(dir) {
				return "", invalid("Invalid managed launcher directory.")
			}
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			dir = filepath.Join(home, ".local/bin")
		}
	}
	if !validPath(dir) {
		return "", input("Use a UTF-8 executable directory without line breaks.")
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if info, e := os.Lstat(dir); e == nil && !info.IsDir() {
		return "", input("The executable directory must be a directory without a symlink.")
	}
	if dir == d.dir || strings.HasPrefix(dir, d.dir+"/") {
		return "", input("The executable directory must be outside the deployment directory.")
	}
	if err = os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return d.canonicalBin(dir)
}

// Check the physical location too. A symlink in an ancestor directory can
// make the launcher part of the tree that a fresh installation replaces.
func (d deployment) canonicalBin(dir string) (string, error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(d.dir))
	if err != nil {
		return "", err
	}
	path := filepath.Join(parent, filepath.Base(d.dir))
	if dir == path || strings.HasPrefix(dir, path+"/") {
		return "", input("The executable directory must be outside the deployment directory.")
	}
	return dir, nil
}

func (d deployment) checkLauncher(bin string, executable func() (string, error)) error {
	owner, hasReceipt, err := record(filepath.Join(bin, receipt))
	if err != nil {
		return err
	}
	if hasReceipt {
		// Rust receipts can retain a trailing slash or .. component. Compare
		// the directories as stored, without collapsing .. across symlinks.
		claimed, oldErr := os.Lstat(strings.TrimRight(owner, "/"))
		selected, err := os.Lstat(d.dir)
		if !filepath.IsAbs(owner) || !validPath(owner) || oldErr != nil || err != nil ||
			!claimed.IsDir() || !selected.IsDir() || !os.SameFile(claimed, selected) {
			return input("The launcher is reserved for another deployment.")
		}
	}
	launcher := filepath.Join(bin, "chromler")
	info, err := regular(launcher)
	if err != nil || info == nil {
		return err
	}
	if hasReceipt {
		return verifyLauncher(launcher, d.path(".chromler-executable"))
	}
	if executable != nil {
		running, err := executable()
		if err != nil {
			return err
		}
		if launcher == running {
			return nil
		}
	}
	return input("The launcher belongs to another installation or program. Select another --bin-dir.")
}

func verifyLauncher(launcher, known string) error {
	// Never read through a symlink, including when another process changes
	// either file between preflight and publication.
	read := func(path string) ([]byte, error) {
		f, _, err := openRegular(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return bounded(f, 64<<20)
	}
	expected, err := read(known)
	if err != nil {
		return err
	}
	actual, err := read(launcher)
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, expected) {
		return input("The launcher differs from the installed copy. Select another --bin-dir.")
	}
	return nil
}

func replaceSetting(source, key, value string) (string, error) {
	lines := strings.Split(strings.TrimSuffix(source, "\n"), "\n")
	count := 0
	for i, line := range lines {
		if strings.HasPrefix(line, key+"=") {
			lines[i] = key + "=" + value
			count++
		}
	}
	if count != 1 {
		return "", invalid("Expected one %s setting in .env.", key)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

func (d deployment) install(o installOptions, update bool) error {
	parent := filepath.Dir(d.dir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	lock, err := d.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	existing, err := d.preflight()
	if err != nil {
		return err
	}
	if update && !existing {
		return input("Run chromler install first.")
	}
	bin, err := d.binDirectory(o.bin, existing)
	if err != nil {
		return err
	}
	if existing && exists(d.path("compose.yaml")) {
		if err = d.owner(checkOwner); err != nil {
			return err
		}
	}
	if err = d.checkLauncher(bin, os.Executable); err != nil {
		return err
	}
	var secrets credentials
	if !existing {
		if err = o.credentials(); err != nil {
			return err
		}
		if secrets, err = o.readCredentials(); err != nil {
			return err
		}
	}
	if update && o.image == "" {
		o.build, _, err = record(d.path(".chromler-source"))
		if err != nil {
			return err
		}
		if o.build == "" {
			o.image, err = d.selectUpdate(o.nonInteractive)
			if err != nil || o.image == "" {
				return err
			}
		}
	}
	if update && exists(d.path("compose.yaml")) {
		if err = d.owner(reserve); err != nil {
			return err
		}
	}
	if o.build != "" {
		o.build, err = filepath.Abs(o.build)
		if err != nil {
			return err
		}
		o.build, err = filepath.EvalSymlinks(o.build)
		if err != nil {
			return err
		}
		if !validPath(o.build) {
			return input("Use a UTF-8 source directory without line breaks.")
		}
	}
	progress("Image", "Preparing the Chromler release")
	image, err := o.selectImage(update)
	if err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".chromler-install-")
	if err != nil {
		return err
	}
	tx := transaction{stage: stage}
	defer tx.close()
	dir := filepath.Join(stage, "bundle")
	if err = extract(image, dir); err != nil {
		return err
	}
	payload := deployment{filepath.Join(stage, "deployment")}
	if err = os.Mkdir(payload.dir, 0700); err != nil {
		return err
	}
	for _, name := range bundle {
		if err = copyFile(filepath.Join(dir, name), payload.path(name), 0644); err != nil {
			return err
		}
	}
	if err = copyFile(filepath.Join(dir, "chromler"), payload.path(".chromler-executable"), 0700); err != nil {
		return err
	}
	progress("Config", "Validating settings offline")
	settings := services{deployment: d}
	var source []byte
	envPath := d.path(".env")
	if existing {
		file := ""
		if !exists(d.path("compose.yaml")) {
			file = payload.path("compose.yaml")
		}
		var current project
		current, err = d.project(file)
		if err != nil {
			return err
		}
		source, err = d.serviceConfig(current)
	} else {
		if err = payload.writeConfiguration(o.initialConfiguration(), secrets); err != nil {
			return err
		}
		source, _, err = readSettings(payload.path("config.jsonc"))
		envPath = payload.path(".env.example")
	}
	if err != nil {
		return err
	}
	env, err := os.ReadFile(envPath)
	if err != nil {
		return err
	}
	updated, err := replaceSetting(string(env), "CHROMLER_IMAGE", image)
	if err != nil {
		return err
	}
	if !existing && o.separateHTTP() {
		updated, err = replaceSetting(updated, "HTTP_WIREGUARD_CONFIG", "./secrets/http-wireguard.conf")
		if err != nil {
			return err
		}
	}
	for name, value := range map[string]string{
		".env": updated, ".chromler-bin": bin, ".chromler-source": o.build,
		".chromler-install": "chromler\n",
	} {
		if err = writeFile(payload.path(name), []byte(value), 0600); err != nil {
			return err
		}
	}
	target, err := payload.project("")
	if err != nil {
		return err
	}
	if err = target.requireRuntime(); err != nil {
		return err
	}
	if err = settings.inspectTarget(image, source); err != nil {
		return err
	}
	images := []string{target.Services["vpn"].Image, target.Services["http-vpn"].Image}
	for _, dependency := range slices.Compact(images) {
		if dependency == "" {
			return dockerError("Cannot resolve VPN images from the Compose bundle.")
		}
		if err = prepareImage(dependency, false); err != nil {
			return err
		}
	}
	progress("Install", "Saving the deployment and launcher")
	if err = d.checkLauncher(bin, os.Executable); err != nil {
		return err
	}
	if err = tx.commit(d, payload, bin, existing); err != nil {
		return err
	}
	if update {
		if err = d.owner(reserve); err != nil {
			return fmt.Errorf("deployment files updated, failed to verify Docker ownership: %w", err)
		}
		if err = settings.applyAll(); err != nil {
			return fmt.Errorf("deployment files updated, service activation failed: %w", err)
		}
		return nil
	}
	launcher := filepath.Join(bin, "chromler")
	fmt.Printf("Installed to %s.\nRun %s start, then %s dashboard.\n", d.dir, launcher, launcher)
	return nil
}

func (d deployment) uninstall() error {
	lock, err := d.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	existing, err := d.preflight()
	if err != nil {
		return err
	}
	if !existing {
		return input("Uninstall requires a managed Chromler deployment.")
	}
	bin, err := d.binDirectory("", true)
	if err != nil {
		return err
	}
	if err = d.checkLauncher(bin, nil); err != nil {
		return err
	}
	launcher := filepath.Join(bin, "chromler")
	if exists(d.path("compose.yaml")) || exists(launcher) || exists(d.path(".chromler-executable")) {
		if err = d.requireFiles(); err != nil {
			return err
		}
		if err = d.owner(preserve); err != nil {
			return err
		}
		if err = d.compose("down", "--remove-orphans"); err != nil {
			return err
		}
		if err = d.checkLauncher(bin, nil); err != nil {
			return err
		}
	}
	// Keep the launcher and its ownership records if the bundle cannot be
	// removed. The operator can still inspect the deployment and recover it.
	files := make([]string, 0, len(bundle)+3)
	for _, name := range bundle {
		files = append(files, d.path(name))
	}
	files = append(files, d.path(".chromler-executable"), filepath.Join(bin, receipt), launcher)
	for _, path := range files {
		if err = removeFile(path); err != nil {
			return err
		}
	}
	fmt.Printf("Uninstalled. Configuration and credentials remain in %s. Docker volumes were kept.\n", d.dir)
	return nil
}
