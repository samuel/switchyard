package tui

import "charm.land/lipgloss/v2"

// Colors use the terminal's 16-color palette so they follow its theme.
var (
	stBorder      = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
	stBorderFocus = lipgloss.NewStyle().Foreground(lipgloss.BrightCyan).Bold(true)
	stHeader      = lipgloss.NewStyle().Foreground(lipgloss.Yellow).Bold(true)
	stDir         = lipgloss.NewStyle().Bold(true)
	stLink        = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
	stSelected    = lipgloss.NewStyle().Foreground(lipgloss.BrightYellow).Bold(true)
	stCursor      = lipgloss.NewStyle().Reverse(true)
	stDim         = lipgloss.NewStyle().Faint(true)
	stError       = lipgloss.NewStyle().Foreground(lipgloss.BrightRed).Bold(true)
	stWarn        = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	stKeyNum      = lipgloss.NewStyle().Bold(true)
	stKeyLabel    = lipgloss.NewStyle().Background(lipgloss.Cyan).Foreground(lipgloss.Black)
	stTitle       = lipgloss.NewStyle().Bold(true)
	stButton      = lipgloss.NewStyle()
	stButtonFocus = lipgloss.NewStyle().Reverse(true).Bold(true)
)
