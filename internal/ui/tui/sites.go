package tui

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/secret"
)

// openSites shows the connection manager.
func (m *model) openSites() tea.Cmd {
	store := m.sess.SiteStore()
	if store == nil {
		m.setStatus("Sites can't be managed here", true)
		return nil
	}
	sites, err := store.Sites()
	if err != nil {
		m.setStatus(err.Error(), true)
		return nil
	}
	l := &list{
		title: "Sites",
		hint:  "Enter opens · a add · e edit · d delete · t test · p password · Esc closes",
		empty: "No sites yet: press a to add one",
	}
	for _, name := range slices.Sorted(maps.Keys(sites)) {
		s := sites[name]
		l.items = append(l.items, listItem{cols: []string{clean(name), clean(s.Type), clean(siteAddress(s))}, data: name})
	}
	p := m.active
	l.onSelect = func(m *model, l *list, it listItem) tea.Cmd {
		m.pop(l)
		loc, err := m.locate(it.data.(string)+":", p)
		if err != nil {
			m.setStatus(err.Error(), true)
			return nil
		}
		return m.navigate(p, loc)
	}
	l.onKey = func(m *model, l *list, key string) tea.Cmd {
		it, ok := l.current()
		name, _ := it.data.(string)
		switch key {
		case "a", "insert":
			return m.push(m.siteForm(l, "", config.Site{Type: "sftp"}))
		case "e":
			if ok {
				return m.push(m.siteForm(l, name, sites[name]))
			}
		case "d", "delete":
			if ok {
				return m.push(m.removeSiteForm(l, name))
			}
		case "p":
			if ok {
				return m.push(m.passwordForm(name))
			}
		case "t":
			if ok {
				m.setStatus("Testing "+name+"…", false)
				return func() tea.Msg {
					n, err := m.sess.TestSite(m.ctx, name)
					if err != nil {
						return errMsg{fmt.Errorf("%s: %w", name, err)}
					}
					return statusMsg{fmt.Sprintf("%s: ok, base holds %d %s", name, n, plural(n, "entry", "entries"))}
				}
			}
		}
		return nil
	}
	return m.push(l)
}

// siteAddress is user@host:port/path, leaving out what isn't set.
func siteAddress(s config.Site) string {
	var b strings.Builder
	if s.User != "" {
		b.WriteString(s.User + "@")
	}
	b.WriteString(s.Host)
	if s.Port != 0 {
		b.WriteString(":" + strconv.Itoa(s.Port))
	}
	if s.Path != "" {
		if s.Host != "" && !strings.HasPrefix(s.Path, "/") {
			b.WriteString(" ")
		}
		b.WriteString(s.Path)
	}
	return b.String()
}

// reopenSites replaces the site list l with a fresh one.
func (m *model) reopenSites(l *list) tea.Cmd {
	m.pop(l)
	return m.openSites()
}

// siteForm adds a site, or edits site old when old isn't "".
func (m *model) siteForm(l *list, old string, s config.Site) *form {
	title := "Add site"
	if old != "" {
		title = "Edit " + old
	}
	schemes := m.opts.Schemes
	if !slices.Contains(schemes, s.Type) {
		schemes = append(slices.Clip(schemes), s.Type)
	}
	port := ""
	if s.Port != 0 {
		port = strconv.Itoa(s.Port)
	}
	f := &form{
		title: title,
		fields: []field{
			textField("name", "Name", old),
			choiceField("type", "Type", schemes, s.Type),
			textField("host", "Host", s.Host),
			textField("port", "Port", port),
			textField("user", "User", s.User),
			textField("path", "Path", s.Path),
			secretField("password", "Password"),
		},
		buttons: []string{"Save", "Cancel"},
	}
	if old != "" {
		f.lines = []string{"Leave the password empty to keep the stored one."}
	}
	store := m.sess.SiteStore()
	f.done = func(m *model, f *form, b int) (tea.Cmd, bool) {
		if b != 0 {
			return nil, false
		}
		name := strings.TrimSpace(f.value("name"))
		if err := config.CheckSiteName(name); err != nil {
			f.err = err.Error()
			return nil, keep
		}
		ns := config.Site{
			Type: f.value("type"), Host: strings.TrimSpace(f.value("host")),
			User: strings.TrimSpace(f.value("user")), Path: strings.TrimSpace(f.value("path")),
			Options: s.Options,
		}
		if p := strings.TrimSpace(f.value("port")); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 || n > 65535 {
				f.err = "port must be a number from 1 to 65535"
				return nil, keep
			}
			ns.Port = n
		}
		if err := saveSite(store, old, name, s, ns); err != nil {
			f.err = err.Error()
			return nil, keep
		}
		if pw := f.value("password"); pw != "" {
			if err := store.SetSecret(name, secret.New(pw)); err != nil {
				f.err = "saved the site, but not the password: " + err.Error()
				return nil, keep
			}
		}
		m.setStatus("Saved site "+name, false)
		return m.reopenSites(l), false
	}
	return f
}

// saveSite writes ns as name, replacing site old (whose settings were prev).
func saveSite(store interface {
	AddSite(string, config.Site) error
	RemoveSite(string) error
}, old, name string, prev, ns config.Site) error {
	if old == "" {
		return store.AddSite(name, ns)
	}
	if err := store.RemoveSite(old); err != nil {
		return err
	}
	if err := store.AddSite(name, ns); err != nil {
		if rerr := store.AddSite(old, prev); rerr != nil {
			return errors.Join(err, fmt.Errorf("restoring %s: %w", old, rerr))
		}
		return err
	}
	return nil
}

func (m *model) removeSiteForm(l *list, name string) *form {
	store := m.sess.SiteStore()
	return &form{
		title:   "Delete site",
		lines:   []string{"Delete site " + clean(name) + " and its stored password? Files on it are not touched."},
		buttons: []string{"Delete", "Cancel"},
		initial: 1,
		danger:  true,
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			if err := store.RemoveSite(name); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			if err := store.SetSecret(name, secret.Value{}); err != nil {
				m.setStatus("Deleted "+name+", but not its password: "+err.Error(), true)
			} else {
				m.setStatus("Deleted site "+name, false)
			}
			return m.reopenSites(l), false
		},
	}
}

func (m *model) passwordForm(name string) *form {
	store := m.sess.SiteStore()
	return &form{
		title:   "Password for " + clean(name),
		lines:   []string{"The password or key passphrase, kept in the system keychain. Leave empty to remove it."},
		fields:  []field{secretField("password", "Password")},
		buttons: []string{"Save", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			v := secret.Value{}
			if pw := f.value("password"); pw != "" {
				v = secret.New(pw)
			}
			if err := store.SetSecret(name, v); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			m.setStatus("Saved the password for "+name, false)
			return nil, false
		},
	}
}
