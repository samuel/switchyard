package registry

import (
	"fmt"
	"net/url"
	"strconv"

	"samuelks.com/switchyard/internal/vfs"
)

// ParseSite turns an ad-hoc site URI ("sftp://deploy@example.com:22", "file://",
// "mem://scratch") into a SiteConfig.
func ParseSite(site string) (SiteConfig, error) {
	u, err := url.Parse(site)
	if err != nil || u.Scheme == "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return SiteConfig{}, fmt.Errorf("site %q: %w", site, vfs.ErrInvalid)
	}
	cfg := SiteConfig{Scheme: u.Scheme, Host: u.Hostname(), User: u.User.Username()}
	if p := u.Port(); p != "" {
		if cfg.Port, err = strconv.Atoi(p); err != nil {
			return SiteConfig{}, fmt.Errorf("site %q: port: %w", site, vfs.ErrInvalid)
		}
	}
	return cfg, nil
}
