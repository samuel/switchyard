package command

// Built-in command IDs.
const (
	AppQuit        = "app.quit"
	AppPalette     = "app.palette"
	AppHelp        = "app.help"
	AppQueue       = "app.queue"
	AppConnections = "app.connections"

	NavUp      = "nav.up"
	NavDown    = "nav.down"
	NavPgUp    = "nav.pgup"
	NavPgDown  = "nav.pgdown"
	NavHome    = "nav.home"
	NavEnd     = "nav.end"
	NavOpen    = "nav.open"
	NavParent  = "nav.parent"
	NavBack    = "nav.back"
	NavForward = "nav.forward"

	PanelSwitch          = "panel.switch"
	PanelSelect          = "panel.select"
	PanelSelectPattern   = "panel.select_pattern"
	PanelUnselectPattern = "panel.unselect_pattern"
	PanelInvert          = "panel.invert"
	PanelRefresh         = "panel.refresh"
	PanelHidden          = "panel.hidden"
	PanelSortNext        = "panel.sort_next"
	PanelSortReverse     = "panel.sort_reverse"
	PanelFilter          = "panel.filter"
	PanelGoto            = "panel.goto"
	PanelView            = "panel.view"
	PanelEdit            = "panel.edit"
	PanelCopy            = "panel.copy"
	PanelMove            = "panel.move"
	PanelRename          = "panel.rename"
	PanelMkdir           = "panel.mkdir"
	PanelDelete          = "panel.delete"
	PanelDeletePermanent = "panel.delete_permanent"
	PanelActions         = "panel.actions"
	PanelSync            = "panel.sync"
	PanelBookmarks       = "panel.bookmarks"
	PanelBookmarkAdd     = "panel.bookmark_add"
	PanelShell           = "panel.shell"
	PanelSame            = "panel.same"

	ViewerClose = "viewer.close"
	ViewerHex   = "viewer.hex"
	ViewerWrap  = "viewer.wrap"

	QueuePause   = "queue.pause"
	QueueResume  = "queue.resume"
	QueueCancel  = "queue.cancel"
	QueueDetails = "queue.details"
	QueueClose   = "queue.close"

	DialogOK     = "dialog.ok"
	DialogCancel = "dialog.cancel"
	DialogNext   = "dialog.next"
	DialogPrev   = "dialog.prev"

	PaletteRun   = "palette.run"
	PaletteClose = "palette.close"
)

// Builtin returns a registry of the built-in commands.
func Builtin() *Registry {
	lists := []Context{Panel, Viewer, Queue, Palette, Dialog}
	return NewRegistry(
		Command{ID: AppQuit, Label: "Quit", Contexts: []Context{Global}},
		Command{ID: AppPalette, Label: "Command palette", Contexts: []Context{Global}, Hidden: true},
		Command{ID: AppHelp, Label: "Help: key bindings", Contexts: []Context{Global}},
		Command{ID: AppQueue, Label: "Transfer queue", Contexts: []Context{Global}},
		Command{ID: AppConnections, Label: "Connections", Contexts: []Context{Global}},

		Command{ID: NavUp, Label: "Cursor up", Contexts: lists, Hidden: true},
		Command{ID: NavDown, Label: "Cursor down", Contexts: lists, Hidden: true},
		Command{ID: NavPgUp, Label: "Page up", Contexts: lists, Hidden: true},
		Command{ID: NavPgDown, Label: "Page down", Contexts: lists, Hidden: true},
		Command{ID: NavHome, Label: "First entry", Contexts: lists, Hidden: true},
		Command{ID: NavEnd, Label: "Last entry", Contexts: lists, Hidden: true},
		Command{ID: NavOpen, Label: "Open", Contexts: []Context{Panel}, Hidden: true},
		Command{ID: NavParent, Label: "Parent directory", Contexts: []Context{Panel}},
		Command{ID: NavBack, Label: "Back", Contexts: []Context{Panel}},
		Command{ID: NavForward, Label: "Forward", Contexts: []Context{Panel}},

		Command{ID: PanelSwitch, Label: "Switch panel", Contexts: []Context{Panel}},
		Command{ID: PanelSelect, Label: "Toggle selection", Contexts: []Context{Panel}, Hidden: true},
		Command{ID: PanelSelectPattern, Label: "Select by pattern", Contexts: []Context{Panel}},
		Command{ID: PanelUnselectPattern, Label: "Unselect by pattern", Contexts: []Context{Panel}},
		Command{ID: PanelInvert, Label: "Invert selection", Contexts: []Context{Panel}},
		Command{ID: PanelRefresh, Label: "Refresh", Contexts: []Context{Panel}},
		Command{ID: PanelHidden, Label: "Show or hide hidden files", Contexts: []Context{Panel}},
		Command{ID: PanelSortNext, Label: "Sort by the next column", Contexts: []Context{Panel}},
		Command{ID: PanelSortReverse, Label: "Reverse sort order", Contexts: []Context{Panel}},
		Command{ID: PanelFilter, Label: "Filter", Contexts: []Context{Panel}},
		Command{ID: PanelGoto, Label: "Go to location", Contexts: []Context{Panel}},
		Command{ID: PanelView, Label: "View", Contexts: []Context{Panel}},
		Command{ID: PanelEdit, Label: "Edit", Contexts: []Context{Panel}},
		Command{ID: PanelCopy, Label: "Copy", Contexts: []Context{Panel}},
		Command{ID: PanelMove, Label: "Move", Contexts: []Context{Panel}},
		Command{ID: PanelRename, Label: "Rename", Contexts: []Context{Panel}},
		Command{ID: PanelMkdir, Label: "Make directory", Contexts: []Context{Panel}},
		Command{ID: PanelDelete, Label: "Delete", Contexts: []Context{Panel}},
		Command{ID: PanelDeletePermanent, Label: "Delete permanently", Contexts: []Context{Panel}},
		Command{ID: PanelActions, Label: "Actions", Contexts: []Context{Panel}},
		Command{ID: PanelSync, Label: "Sync to the other panel", Contexts: []Context{Panel}},
		Command{ID: PanelBookmarks, Label: "Bookmarks and recent locations", Contexts: []Context{Panel}},
		Command{ID: PanelBookmarkAdd, Label: "Bookmark this directory", Contexts: []Context{Panel}},
		Command{ID: PanelShell, Label: "Shell in this directory", Contexts: []Context{Panel}},
		Command{ID: PanelSame, Label: "Show this directory in the other panel", Contexts: []Context{Panel}},

		Command{ID: ViewerClose, Label: "Close viewer", Contexts: []Context{Viewer}},
		Command{ID: ViewerHex, Label: "Toggle hex", Contexts: []Context{Viewer}},
		Command{ID: ViewerWrap, Label: "Toggle wrapping", Contexts: []Context{Viewer}},

		Command{ID: QueuePause, Label: "Pause job", Contexts: []Context{Queue}},
		Command{ID: QueueResume, Label: "Resume job", Contexts: []Context{Queue}},
		Command{ID: QueueCancel, Label: "Cancel job", Contexts: []Context{Queue}},
		Command{ID: QueueDetails, Label: "Job details", Contexts: []Context{Queue}},
		Command{ID: QueueClose, Label: "Close queue", Contexts: []Context{Queue}},

		Command{ID: DialogOK, Label: "OK", Contexts: []Context{Dialog}, Hidden: true},
		Command{ID: DialogCancel, Label: "Cancel", Contexts: []Context{Dialog}, Hidden: true},
		Command{ID: DialogNext, Label: "Next field", Contexts: []Context{Dialog}, Hidden: true},
		Command{ID: DialogPrev, Label: "Previous field", Contexts: []Context{Dialog}, Hidden: true},

		Command{ID: PaletteRun, Label: "Run", Contexts: []Context{Palette}, Hidden: true},
		Command{ID: PaletteClose, Label: "Close palette", Contexts: []Context{Palette}, Hidden: true},
	)
}
