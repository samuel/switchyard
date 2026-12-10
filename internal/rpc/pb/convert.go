package pb

import (
	"io/fs"
	"maps"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
)

// Go enums start at 0; their proto values start at 1, after UNSPECIFIED.

// Time converts a time, leaving the zero time unset.
func Time(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// GoTime converts a timestamp; unset becomes the zero time.
func GoTime(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

// Secrets reveals secret values for a request.
func Secrets(m map[string]secret.Value) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v.Reveal()
	}
	return out
}

// GoSecrets wraps request values as secrets.
func GoSecrets(m map[string]string) map[string]secret.Value {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]secret.Value, len(m))
	for k, v := range m {
		out[k] = secret.New(v)
	}
	return out
}

// FromLocation converts a location.
func FromLocation(l vfs.Location) *Location {
	return &Location{Site: l.Site, Path: l.Path}
}

// GoLocation converts a location; nil is the zero location.
func GoLocation(l *Location) vfs.Location {
	return vfs.Location{Site: l.GetSite(), Path: l.GetPath()}
}

// FromEntry converts an entry.
func FromEntry(e vfs.Entry) *Entry {
	return &Entry{
		Name: e.Name, Path: e.Path, Type: EntryType(e.Type + 1), Size: e.Size, ModTime: Time(e.ModTime),
		Mode: uint32(e.Mode), Target: e.Target, Owner: e.Owner, Group: e.Group, Id: e.ID, Meta: maps.Clone(e.Meta),
	}
}

// GoEntry converts an entry.
func GoEntry(e *Entry) vfs.Entry {
	return vfs.Entry{
		Name: e.GetName(), Path: e.GetPath(), Type: vfs.EntryType(max(e.GetType()-1, 0)), Size: e.GetSize(),
		ModTime: GoTime(e.GetModTime()), Mode: fs.FileMode(e.GetMode()), Target: e.GetTarget(), Owner: e.GetOwner(),
		Group: e.GetGroup(), ID: e.GetId(), Meta: e.GetMeta(),
	}
}

// FromInfo converts backend info.
func FromInfo(i vfs.Info) *Info {
	c := i.Caps
	return &Info{Scheme: i.Scheme, Name: i.Name, Home: i.Home, Caps: &Caps{
		MaxConns: int32(c.MaxConns), ListCache: ListCachePolicy(c.ListCache + 1), CaseInsensitive: c.CaseInsensitive, //nolint:gosec // small counts
		NormalizationInsensitive: c.NormalizationInsensitive, PreservesModTime: c.PreservesModTime,
		AtomicRename: c.AtomicRename, OpenOffset: c.OpenOffset, CreateOffset: c.CreateOffset,
		MaxPathLen: int32(c.MaxPathLen), MaxNameLen: int32(c.MaxNameLen), //nolint:gosec // small counts
	}}
}

// GoInfo converts backend info.
func GoInfo(i *Info) vfs.Info {
	c := i.GetCaps()
	return vfs.Info{Scheme: i.GetScheme(), Name: i.GetName(), Home: i.GetHome(), Caps: vfs.Caps{
		MaxConns: int(c.GetMaxConns()), ListCache: vfs.ListCachePolicy(max(c.GetListCache()-1, 0)),
		CaseInsensitive: c.GetCaseInsensitive(), NormalizationInsensitive: c.GetNormalizationInsensitive(),
		PreservesModTime: c.GetPreservesModTime(), AtomicRename: c.GetAtomicRename(), OpenOffset: c.GetOpenOffset(),
		CreateOffset: c.GetCreateOffset(), MaxPathLen: int(c.GetMaxPathLen()), MaxNameLen: int(c.GetMaxNameLen()),
	}}
}

// FromHashCost converts a hash cost.
func FromHashCost(c vfs.HashCost) HashCost { return HashCost(c + 1) }

// GoHashCost converts a hash cost.
func GoHashCost(c HashCost) vfs.HashCost { return vfs.HashCost(max(c-1, 0)) }

// FromParamSpec converts a parameter spec.
func FromParamSpec(p vfs.ParamSpec) *ParamSpec {
	return &ParamSpec{Key: p.Key, Label: p.Label, Kind: ParamKind(p.Kind + 1), Choices: p.Choices, Default: p.Default, Required: p.Required, Help: p.Help}
}

// GoParamSpec converts a parameter spec.
func GoParamSpec(p *ParamSpec) vfs.ParamSpec {
	return vfs.ParamSpec{
		Key: p.GetKey(), Label: p.GetLabel(), Kind: vfs.ParamKind(max(p.GetKind()-1, 0)), Choices: p.GetChoices(),
		Default: p.GetDefault(), Required: p.GetRequired(), Help: p.GetHelp(),
	}
}

// FromActionSpec converts an action spec.
func FromActionSpec(s action.Spec) *ActionSpec {
	out := &ActionSpec{
		Id: s.ID, Label: s.Label, Description: s.Description, Scope: ActionScope(s.Scope + 1),
		MinEntries: int32(s.MinEntries), MaxEntries: int32(s.MaxEntries), Destructive: s.Destructive, //nolint:gosec // small counts
	}
	for _, p := range s.Params {
		out.Params = append(out.Params, FromParamSpec(p))
	}
	return out
}

// GoActionSpec converts an action spec.
func GoActionSpec(s *ActionSpec) action.Spec {
	out := action.Spec{
		ID: s.GetId(), Label: s.GetLabel(), Description: s.GetDescription(), Scope: action.Scope(max(s.GetScope()-1, 0)),
		MinEntries: int(s.GetMinEntries()), MaxEntries: int(s.GetMaxEntries()), Destructive: s.GetDestructive(),
	}
	for _, p := range s.GetParams() {
		out.Params = append(out.Params, GoParamSpec(p))
	}
	return out
}

// FromActionRequest converts an action request, revealing its secrets.
func FromActionRequest(r action.Request) *ActionRequest {
	return &ActionRequest{Id: r.ID, Dir: r.Dir, Paths: r.Paths, Params: r.Params, Secrets: Secrets(r.Secrets)}
}

// GoActionRequest converts an action request.
func GoActionRequest(r *ActionRequest) action.Request {
	return action.Request{ID: r.GetId(), Dir: r.GetDir(), Paths: r.GetPaths(), Params: r.GetParams(), Secrets: GoSecrets(r.GetSecrets())}
}

// FromDownloadSource converts a download source for a request, revealing its secrets.
func FromDownloadSource(d *action.DownloadSource) *DownloadSource {
	if d == nil {
		return nil
	}
	out := &DownloadSource{Headers: Secrets(d.Headers), Name: d.Name, Size: d.Size, Ranged: d.Ranged, RenewToken: d.RenewToken}
	if h, ok := strings.CutPrefix(d.URL.Reveal(), HandlePrefix); ok {
		out.Handle = h
	} else {
		out.Url = d.URL.Reveal()
	}
	return out
}

// GoDownloadSource converts a download source. A handle becomes a URL marked with
// HandlePrefix.
func GoDownloadSource(d *DownloadSource) *action.DownloadSource {
	if d == nil {
		return nil
	}
	url := d.GetUrl()
	if h := d.GetHandle(); h != "" {
		url = HandlePrefix + h
	}
	return &action.DownloadSource{
		URL: secret.New(url), Headers: GoSecrets(d.GetHeaders()), Name: d.GetName(), Size: d.GetSize(),
		Ranged: d.GetRanged(), RenewToken: d.GetRenewToken(),
	}
}

// FromActionResult converts an action result. The download, if any, carries handle in
// place of its secrets.
func FromActionResult(r action.Result, handle string) *ActionResult {
	out := &ActionResult{Message: r.Message, Refresh: r.Refresh}
	if r.Download != nil {
		out.Download = &DownloadSource{
			Name: r.Download.Name, Size: r.Download.Size, Ranged: r.Download.Ranged,
			RenewToken: r.Download.RenewToken, Handle: handle,
		}
	}
	if r.Open != nil {
		out.Open = FromLocation(*r.Open)
	}
	return out
}

// HandlePrefix marks a DownloadSource URL that is a handle to a source the daemon keeps.
const HandlePrefix = "switchyard-download-handle:"

// GoActionResult converts an action result. A download's URL becomes its handle, marked
// with HandlePrefix, for a JobSpec to pass back.
func GoActionResult(r *ActionResult) action.Result {
	out := action.Result{Message: r.GetMessage(), Refresh: r.GetRefresh()}
	if d := r.GetDownload(); d != nil {
		out.Download = &action.DownloadSource{
			URL: secret.New(HandlePrefix + d.GetHandle()), Name: d.GetName(), Size: d.GetSize(),
			Ranged: d.GetRanged(), RenewToken: d.GetRenewToken(),
		}
	}
	if r.Open != nil {
		l := GoLocation(r.Open)
		out.Open = &l
	}
	return out
}
