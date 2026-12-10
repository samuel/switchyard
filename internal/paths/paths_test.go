package paths

import (
	"path/filepath"
	"testing"
)

func TestResolve(t *testing.T) {
	j := filepath.Join
	tests := []struct {
		name string
		goos string
		env  map[string]string
		want Dirs
	}{
		{
			name: "darwin",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/me", "XDG_CONFIG_HOME": "/ignored"},
			want: Dirs{
				Config: j("/Users/me", "Library", "Application Support", "switchyard"),
				State:  j("/Users/me", "Library", "Application Support", "switchyard", "state"),
				Log:    j("/Users/me", "Library", "Logs", "switchyard"),
				Cache:  j("/Users/me", "Library", "Caches", "switchyard"),
				Run:    j("/Users/me", "Library", "Application Support", "switchyard", "run"),
			},
		},
		{
			name: "linux defaults",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/me"},
			want: Dirs{
				Config: j("/home/me", ".config", "switchyard"),
				State:  j("/home/me", ".local", "state", "switchyard"),
				Log:    j("/home/me", ".local", "state", "switchyard", "logs"),
				Cache:  j("/home/me", ".cache", "switchyard"),
			},
		},
		{
			name: "linux XDG",
			goos: "linux",
			env: map[string]string{
				"HOME":            "/home/me",
				"XDG_CONFIG_HOME": "/xdg/config",
				"XDG_STATE_HOME":  "/xdg/state",
				"XDG_CACHE_HOME":  "/xdg/cache",
				"XDG_RUNTIME_DIR": "/run/user/1000",
			},
			want: Dirs{
				Config: j("/xdg/config", "switchyard"),
				State:  j("/xdg/state", "switchyard"),
				Log:    j("/xdg/state", "switchyard", "logs"),
				Cache:  j("/xdg/cache", "switchyard"),
				Run:    j("/run/user/1000", "switchyard"),
			},
		},
		{
			name: "linux relative XDG ignored",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/me", "XDG_STATE_HOME": "rel/state"},
			want: Dirs{
				Config: j("/home/me", ".config", "switchyard"),
				State:  j("/home/me", ".local", "state", "switchyard"),
				Log:    j("/home/me", ".local", "state", "switchyard", "logs"),
				Cache:  j("/home/me", ".cache", "switchyard"),
			},
		},
		{
			name: "linux XDG without HOME",
			goos: "linux",
			env: map[string]string{
				"XDG_CONFIG_HOME": "/xdg/config",
				"XDG_STATE_HOME":  "/xdg/state",
				"XDG_CACHE_HOME":  "/xdg/cache",
			},
			want: Dirs{
				Config: j("/xdg/config", "switchyard"),
				State:  j("/xdg/state", "switchyard"),
				Log:    j("/xdg/state", "switchyard", "logs"),
				Cache:  j("/xdg/cache", "switchyard"),
			},
		},
		{
			name: "windows",
			goos: "windows",
			env:  map[string]string{"AppData": `C:\Roaming`, "LocalAppData": `C:\Local`},
			want: Dirs{
				Config: j(`C:\Roaming`, "switchyard"),
				State:  j(`C:\Local`, "switchyard", "state"),
				Log:    j(`C:\Local`, "switchyard", "logs"),
				Cache:  j(`C:\Local`, "switchyard", "cache"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolve(tt.goos, func(k string) string { return tt.env[k] })
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestResolveMissingHome(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			if _, err := resolve(goos, func(string) string { return "" }); err == nil {
				t.Error("expected an error")
			}
		})
	}
}
