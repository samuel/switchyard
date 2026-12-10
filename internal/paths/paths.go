// Package paths resolves the per-user directories Switchyard uses for config, state, logs,
// and cache on each platform.
package paths

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

const appName = "switchyard"

// Dirs holds the per-user directories. None of them is created by Resolve.
type Dirs struct {
	// Config holds config.toml and keymap.toml.
	Config string
	// State holds data that must survive restarts: the job DB, bookmarks, recent locations.
	State string
	// Log holds log files.
	Log string
	// Cache holds data that can be deleted at any time, such as viewer and editor temp files.
	Cache string
	// Run holds the daemon's socket and lock file; empty where the platform has no
	// per-user runtime directory.
	Run string
}

// Resolve returns the directories for the current user and platform.
func Resolve() (Dirs, error) {
	return resolve(runtime.GOOS, os.Getenv)
}

// resolve implements Resolve for goos with environment lookups through getenv.
//
// On Linux and other Unix systems it follows the XDG base directory spec, which ignores
// relative paths in XDG_* variables. Logs go under the state directory, as the spec suggests.
func resolve(goos string, getenv func(string) string) (Dirs, error) {
	switch goos {
	case "darwin", "ios":
		home := getenv("HOME")
		if home == "" {
			return Dirs{}, errors.New("$HOME is not set")
		}
		lib := filepath.Join(home, "Library")
		return Dirs{
			Config: filepath.Join(lib, "Application Support", appName),
			State:  filepath.Join(lib, "Application Support", appName, "state"),
			Log:    filepath.Join(lib, "Logs", appName),
			Cache:  filepath.Join(lib, "Caches", appName),
			Run:    filepath.Join(lib, "Application Support", appName, "run"),
		}, nil
	case "windows":
		roaming := getenv("AppData")
		if roaming == "" {
			return Dirs{}, errors.New("%AppData% is not set")
		}
		local := getenv("LocalAppData")
		if local == "" {
			return Dirs{}, errors.New("%LocalAppData% is not set")
		}
		return Dirs{
			Config: filepath.Join(roaming, appName),
			State:  filepath.Join(local, appName, "state"),
			Log:    filepath.Join(local, appName, "logs"),
			Cache:  filepath.Join(local, appName, "cache"),
		}, nil
	default:
		home := getenv("HOME")
		xdg := func(key, fallback string) (string, error) {
			if dir := getenv(key); filepath.IsAbs(dir) {
				return dir, nil
			}
			if home == "" {
				return "", errors.New("neither $" + key + " nor $HOME is set")
			}
			return filepath.Join(home, fallback), nil
		}
		config, err := xdg("XDG_CONFIG_HOME", ".config")
		if err != nil {
			return Dirs{}, err
		}
		state, err := xdg("XDG_STATE_HOME", filepath.Join(".local", "state"))
		if err != nil {
			return Dirs{}, err
		}
		cache, err := xdg("XDG_CACHE_HOME", ".cache")
		if err != nil {
			return Dirs{}, err
		}
		var run string
		if dir := getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(dir) {
			run = filepath.Join(dir, appName)
		}
		return Dirs{
			Config: filepath.Join(config, appName),
			State:  filepath.Join(state, appName),
			Log:    filepath.Join(state, appName, "logs"),
			Cache:  filepath.Join(cache, appName),
			Run:    run,
		}, nil
	}
}
