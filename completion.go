package main

import (
	"log/slog"

	"github.com/charmbracelet/lipgloss"
)

// CompletionDialog represents the autocompletion pop-up
type CompletionDialog struct {
	Options           []string
	Selected          int
	Visible           bool
	Width             int
	MaxHeight         int // Maximum height when scrolling is needed
	Offset            int
	PositionX         int
	PositionY         int
	Style             lipgloss.Style
	SelectedItemStyle lipgloss.Style
	ScrollMargin      int
}

// NewCompletionDialog creates a new completion dialog
func NewCompletionDialog() CompletionDialog {
	return CompletionDialog{
		Options:   []string{},
		Selected:  0,
		Visible:   false,
		Width:     30,
		MaxHeight: 10, // Maximum height when there are many options
		Offset:    0,
		Style: lipgloss.NewStyle().
			Border(borderFor()).
			BorderForeground(globalTheme.SuccessColor).
			Background(globalTheme.ModalBackground).
			Foreground(globalTheme.ToastTextColor),
		SelectedItemStyle: lipgloss.NewStyle().
			Background(globalTheme.SuccessColor).
			Foreground(globalTheme.ToastTextColor),
		ScrollMargin: 4,
	}
}

// SetOptions updates the completion options
func (c *CompletionDialog) SetOptions(options []string) {
	c.Options = options
	if c.Selected >= len(options) {
		c.Selected = len(options) - 1
	}
	if c.Selected < 0 {
		c.Selected = 0
	}
	c.Offset = 0
}

// Show makes the dialog visible
func (c *CompletionDialog) Show() {
	c.Visible = true
}

// Hide makes the dialog invisible
func (c *CompletionDialog) Hide() {
	c.Visible = false
}

// SelectNext moves selection to the next item
func (c *CompletionDialog) SelectNext() {
	slog.Debug("Select Next")
	if len(c.Options) == 0 {
		return
	}
	next := c.Selected + 1
	if next >= len(c.Options) {
		return
	}
	effectiveHeight := c.getEffectiveHeight()
	slog.Debug(">>>", "next", next, "offset", c.Offset, "height", effectiveHeight)
	if next >= c.Offset+effectiveHeight-c.ScrollMargin {
		if c.Offset < len(c.Options)-effectiveHeight {
			c.Offset++
		}
	}
	c.Selected = next
}

// SelectPrev moves selection to the previous item
func (c *CompletionDialog) SelectPrev() {
	slog.Debug("Select Prev")
	if c.Selected > 0 {
		c.Selected--
		slog.Debug(">>>", "selected", c.Selected, "offset", c.Offset)
		if c.Selected < c.Offset+c.ScrollMargin {
			if c.Offset > 0 {
				c.Offset--
			}
		}
	}
}

// GetSelected returns the currently selected option
func (c CompletionDialog) GetSelected() string {
	if c.Selected >= 0 && c.Selected < len(c.Options) {
		return c.Options[c.Selected]
	}
	return ""
}

// getEffectiveHeight returns the actual height based on number of options
func (c CompletionDialog) getEffectiveHeight() int {
	if len(c.Options) == 0 {
		return 0
	}
	if len(c.Options) < c.MaxHeight {
		return len(c.Options)
	}
	return c.MaxHeight
}

// View renders the completion dialog
func (c CompletionDialog) View() string {
	if !c.Visible || len(c.Options) == 0 {
		return ""
	}

	effectiveHeight := c.getEffectiveHeight()
	start := c.Offset
	end := c.Offset + effectiveHeight

	// Ensure end doesn't exceed available options
	if end > len(c.Options) {
		end = len(c.Options)
	}

	lines := make([]string, 0, effectiveHeight)

	// Only add actual options, no "..." padding
	for i := start; i < end; i++ {
		option := c.Options[i]
		if i == c.Selected {
			lines = append(lines, c.SelectedItemStyle.Render(option))
		} else {
			lines = append(lines, option)
		}
	}

	// Join the lines and render with style
	content := lipgloss.JoinVertical(lipgloss.Left, lines...)
	return c.Style.Render(content)
}
