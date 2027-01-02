package picker_test

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/picker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModel_Update_CursorMovement(t *testing.T) {
	t.Parallel()

	items := []string{"alpha", "beta", "gamma"}
	model := picker.NewModel("Pick one:", items)

	// Initial cursor is 0
	assert.Equal(t, 0, model.Cursor())

	// Move down
	updated, _ := model.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	model = assertModel(t, updated)
	assert.Equal(t, 1, model.Cursor())

	// Move down again
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	model = assertModel(t, updated)
	assert.Equal(t, 2, model.Cursor())

	// Move down at bottom — stays at 2
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	model = assertModel(t, updated)
	assert.Equal(t, 2, model.Cursor())

	// Move up
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'k', Text: "k"})
	model = assertModel(t, updated)
	assert.Equal(t, 1, model.Cursor())

	// Move up to top
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'k', Text: "k"})
	model = assertModel(t, updated)
	assert.Equal(t, 0, model.Cursor())

	// Move up at top — stays at 0
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'k', Text: "k"})
	model = assertModel(t, updated)
	assert.Equal(t, 0, model.Cursor())
}

func TestModel_Update_Selection(t *testing.T) {
	t.Parallel()

	items := []string{"alpha", "beta", "gamma"}
	model := picker.NewModel("Pick one:", items)

	// Move to "beta"
	updated, _ := model.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	model = assertModel(t, updated)

	// Press enter
	updated, cmd := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model = assertModel(t, updated)
	assert.Equal(t, "beta", model.Selected())
	assert.False(t, model.Cancelled())
	assert.NotNil(t, cmd)
}

func TestModel_Update_CancelEsc(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"a", "b"})

	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	mdl = assertModel(t, updated)
	assert.True(t, mdl.Cancelled())
	assert.Empty(t, mdl.Selected())
	assert.NotNil(t, cmd)
}

func TestModel_Update_CancelQ(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"a", "b"})

	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	mdl = assertModel(t, updated)
	assert.True(t, mdl.Cancelled())
	assert.NotNil(t, cmd)
}

func TestModel_Update_NonKeyMsg(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"a", "b"})

	// Send a non-key message (window size)
	updated, cmd := mdl.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	result := assertModel(t, updated)
	assert.Equal(t, 0, result.Cursor())
	assert.False(t, result.Cancelled())
	assert.Empty(t, result.Selected())
	assert.Nil(t, cmd)
}

func TestModel_Update_IgnoresKeyReleasesAndPasteOutsideFilter(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta"})

	for _, msg := range []tea.Msg{
		tea.KeyReleaseMsg{Code: 'j', Text: "j"},
		tea.KeyReleaseMsg{Code: 'q', Text: "q"},
		tea.PasteMsg{Content: "/"},
	} {
		updated, cmd := mdl.Update(msg)
		mdl = assertModel(t, updated)
		assert.Nil(t, cmd)
	}

	assert.Zero(t, mdl.Cursor())
	assert.False(t, mdl.Cancelled())
	assert.False(t, mdl.FilterActive())
}

func TestModel_View(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Select cluster:", []string{"dev", "staging"})
	view := mdl.View().Content

	assert.Contains(t, view, "Select cluster:")
	assert.Contains(t, view, "dev")
	assert.Contains(t, view, "staging")
	assert.Contains(t, view, "esc/q cancel")
}

func TestRun_EmptyItems(t *testing.T) {
	t.Parallel()

	_, err := picker.Run("Pick:", []string{})
	require.Error(t, err)
	require.ErrorIs(t, err, picker.ErrNoItems)
}

func TestModel_SelectFirstItem(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"only"})

	// Select immediately without moving
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	mdl = assertModel(t, updated)
	assert.Equal(t, "only", mdl.Selected())
}

func TestModel_EnterWithEmptyItems(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", nil)

	// Pressing enter on an empty model should not panic
	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	mdl = assertModel(t, updated)
	assert.Empty(t, mdl.Selected())
	assert.Nil(t, cmd)
}

// assertModel performs a checked type assertion from tea.Model to picker.Model.
func assertModel(t *testing.T, teaModel tea.Model) picker.Model {
	t.Helper()

	result, ok := teaModel.(picker.Model)
	require.True(t, ok, "expected picker.Model, got %T", teaModel)

	return result
}

func TestModel_FilterMode_EnterAndExit(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta", "gamma"})

	// Press "/" to enter filter mode
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)
	assert.True(t, mdl.FilterActive())
	assert.Empty(t, mdl.Filter())

	// Press Esc to exit filter mode
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	mdl = assertModel(t, updated)
	assert.False(t, mdl.FilterActive())
	assert.Empty(t, mdl.Filter())
}

func TestModel_FilterMode_TypeToFilter(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta", "gamma"})

	// Enter filter mode
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)

	// Type "al" to filter
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	mdl = assertModel(t, updated)
	assert.Equal(t, "al", mdl.Filter())

	view := mdl.View().Content
	assert.Contains(t, view, "Filter: al_")
	assert.Contains(t, view, "alpha")
	assert.NotContains(t, view, "  beta")
	assert.NotContains(t, view, "  gamma")
}

func TestModel_FilterMode_UsesKeyTextAndPaste(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"beta alpha", "beta β"})

	for _, msg := range []tea.Msg{
		tea.KeyPressMsg{Code: '/', Text: "/"},
		tea.PasteMsg{Content: "Beta"},
		tea.KeyPressMsg{Code: tea.KeySpace, Text: " "},
		tea.KeyPressMsg{Code: 'β', Text: "β"},
		tea.KeyReleaseMsg{Code: 'β', Text: "β"},
	} {
		updated, cmd := mdl.Update(msg)
		mdl = assertModel(t, updated)
		assert.Nil(t, cmd)
	}

	assert.Equal(t, "Beta β", mdl.Filter())

	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	mdl = assertModel(t, updated)
	assert.Equal(t, "beta β", mdl.Selected())
	assert.NotNil(t, cmd)
}

func TestModel_FilterMode_PasteStaysOnOneLine(t *testing.T) {
	t.Parallel()

	for pasted, want := range map[string]string{
		"a\nb\nc":          "a b c",
		"alpha\r\n":        "alpha",
		"al\x1b[2Jpha\x07": "al[2Jpha",
	} {
		mdl := picker.NewModel("Pick:", []string{"alpha"})
		height := strings.Count(mdl.View().Content, "\n")

		for _, msg := range []tea.Msg{
			tea.KeyPressMsg{Code: '/', Text: "/"},
			tea.PasteMsg{Content: pasted},
		} {
			updated, _ := mdl.Update(msg)
			mdl = assertModel(t, updated)
		}

		assert.Equal(t, want, mdl.Filter())
		assert.Equal(t, height, strings.Count(mdl.View().Content, "\n"))
	}
}

func TestModel_View_SurvivesAnItemWithManyLines(t *testing.T) {
	t.Parallel()

	assert.Contains(t, picker.NewModel("Pick:", []string{"a\nb\nc\nd\ne"}).View().Content, "cancel")
}

func TestModel_FilterMode_BackspaceRemovesChar(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta"})

	// Enter filter mode and type "al"
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'l', Text: "l"})
	mdl = assertModel(t, updated)
	assert.Equal(t, "al", mdl.Filter())

	// Backspace removes last char
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	mdl = assertModel(t, updated)
	assert.Equal(t, "a", mdl.Filter())
}

func TestModel_FilterMode_SelectFilteredItem(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta", "gamma"})

	// Enter filter mode and type "bet"
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'e', Text: "e"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 't', Text: "t"})
	mdl = assertModel(t, updated)

	// Only "beta" should match; enter selects it
	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	mdl = assertModel(t, updated)
	assert.Equal(t, "beta", mdl.Selected())
	assert.NotNil(t, cmd)
}

func TestModel_FilterMode_NoMatches(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta"})

	// Enter filter mode and type "zzz" (no matches)
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)
	updated, _ = mdl.Update(tea.KeyPressMsg{Code: 'z', Text: "z"})
	mdl = assertModel(t, updated)

	view := mdl.View().Content
	assert.Contains(t, view, "(no matches)")

	// Enter on empty filtered list does nothing
	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	mdl = assertModel(t, updated)
	assert.Empty(t, mdl.Selected())
	assert.Nil(t, cmd)
}

func TestModel_FilterMode_CancelWithCtrlC(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"alpha", "beta"})

	// Enter filter mode
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)

	// Ctrl+C cancels even in filter mode
	updated, cmd := mdl.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	mdl = assertModel(t, updated)
	assert.True(t, mdl.Cancelled())
	assert.NotNil(t, cmd)
}

func TestModel_FilterMode_ViewShowsHint(t *testing.T) {
	t.Parallel()

	mdl := picker.NewModel("Pick:", []string{"a", "b"})

	// Normal mode shows filter hint
	view := mdl.View().Content
	assert.Contains(t, view, "/ filter")

	// Filter mode shows different hint
	updated, _ := mdl.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	mdl = assertModel(t, updated)
	filterView := mdl.View().Content
	assert.Contains(t, filterView, "esc clear filter")
}

// Bubble Tea v2 leaves old lines on the screen when a view gets shorter.
func TestModel_ViewKeepsItsHeight(t *testing.T) {
	t.Parallel()

	var model tea.Model = picker.NewModel("Select:", []string{"dev", "staging", "production"})

	height := lipgloss.Height(model.View().Content)

	for _, msg := range []tea.KeyPressMsg{
		{Code: '/', Text: "/"},
		{Code: 'v', Text: "v"},
		{Code: 'z', Text: "z"},
		{Code: tea.KeyBackspace},
		{Code: tea.KeyEscape},
	} {
		model, _ = model.Update(msg)
		assert.Equal(t, height, lipgloss.Height(model.View().Content), "after %s", msg)
	}
}
