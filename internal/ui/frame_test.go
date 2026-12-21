package ui

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"github.com/kjanat/udm-iptv/internal/config/configtest"
)

func TestDHCPOptionsHelpDocumentsInputInPopup(t *testing.T) {
	frame := NewFrame(wizardForm(newPage(huh.NewInput().Key("dhcp-options"))), "")
	frame.Init()
	frame.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyF1})
	view := plain(frame)
	for _, want := range []string{"-O staticroutes -V IPTV_RG", "-H NAME", "quotes do not group words", "not blocked", "udhcpc --help"} {
		if !strings.Contains(view, want) {
			t.Errorf("popup missing %q", want)
		}
	}
	if height := lipgloss.Height(frame.helpBox()); height > 40 {
		t.Errorf("help popup exceeds terminal: %d rows", height)
	}
}

func TestHelpScrollsInsidePopup(t *testing.T) {
	frame := NewFrame(wizardForm(newPage(huh.NewInput().Key("dhcp-options"))), "")
	frame.Init()
	frame.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyF1})
	if height := lipgloss.Height(frame.helpBox()); height > 22 {
		t.Fatalf("popup does not fit: %d rows\n%s", height, frame.helpBox())
	}
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	if !frame.help || frame.helpOffset == 0 || !strings.Contains(frame.helpBox(), "list.") {
		t.Fatalf("cannot scroll to the end of help:\n%s", frame.helpBox())
	}
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if frame.help || focusedKey(frame.wizard.Form) != "dhcp-options" {
		t.Fatal("closing help changed the question")
	}
}

func TestDHCPHelpRendersOSC8DocumentationLink(t *testing.T) {
	frame := NewFrame(wizardForm(newPage(huh.NewInput().Key("dhcp-options"))), "")
	frame.Init()
	frame.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyF1})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	view := frame.View().Content
	if !strings.Contains(view, "\x1b]8;;"+udhcpcDocumentationURL) {
		t.Fatal("documentation link is not an OSC 8 hyperlink in the rendered popup")
	}
	if !strings.Contains(view, "\x1b]8;;\x07") && !strings.Contains(view, "\x1b]8;;\x1b\\") {
		t.Fatal("documentation hyperlink is not closed")
	}
}

func TestFirstPageIsRecognizedOnEveryField(t *testing.T) {
	value := configtest.Custom()
	fields := newFormValues(value)
	groups, _, _ := configurationGroups(&value, []Port{{Name: "eth8"}}, "", &fields, true)
	frame := NewFrame(wizardForm(groups[1:]...).steps(1, 0), "")
	frame.Init()
	frame.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	focusPage(frame, "vlan")
	frame.Update(huh.NextField())
	if focusedKey(frame.wizard.Form) != "dhcp" {
		t.Fatalf("focus did not move to the second field, focused %q", focusedKey(frame.wizard.Form))
	}
	if !frame.wizard.onFirstPage() {
		t.Fatal("second field of the first page not recognized as the first page")
	}
	if p, ok := frame.wizard.focusedPage(); !ok || p.keys[0] != "vlan" {
		t.Fatal("focused page not found from its second field")
	}
	_, cmd := frame.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	frame.Update(cmd())
	if focusedKey(frame.wizard.Form) != "vlan" || frame.wizard.wentBack {
		t.Fatal("escape on the second field must step to the first field, not out of the form")
	}
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if !frame.quitPrompt || frame.wizard.wentBack {
		t.Fatal("a second escape in a row must offer to leave")
	}
	frame.Update(tea.KeyPressMsg{Text: "n", Code: 'n'})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if !frame.wizard.wentBack {
		t.Fatal("escape on the first field of the first page must step back a form")
	}
}

func TestNarrowTerminalDoesNotPanic(t *testing.T) {
	value := configtest.Custom()
	for _, size := range []tea.WindowSizeMsg{{Width: 10, Height: 5}, {Width: 30, Height: 8}, {Width: 1, Height: 1}} {
		frame := NewFrame(wizardForm(newPage(telemetryConsent(&value.Telemetry))).steps(3, 9), "")
		frame.Init()
		frame.Update(size)
		if view := frame.View().Content; !strings.Contains(view, "Question 4 of 13") {
			t.Fatalf("%dx%d: progress text missing", size.Width, size.Height)
		}
	}
}

func TestEscapeClosesHelpLikeAnyOtherKey(t *testing.T) {
	value := configtest.Custom()
	fields := newFormValues(value)
	groups, _, _ := configurationGroups(&value, []Port{{Name: "eth8"}}, "", &fields, true)
	frame := NewFrame(wizardForm(groups[1:]...).steps(1, 0), "")
	frame.Init()
	frame.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	focusPage(frame, "vlan")
	for _, closing := range []tea.KeyPressMsg{{Code: tea.KeyEscape}, {Code: tea.KeyF1}, {Text: "x", Code: 'x'}} {
		frame.Update(tea.KeyPressMsg{Code: tea.KeyF1})
		if !frame.help {
			t.Fatal("F1 did not open the help")
		}
		frame.Update(closing)
		if frame.help {
			t.Fatalf("%s left the help open", closing)
		}
		if frame.quitPrompt || frame.wizard.wentBack {
			t.Fatalf("%s closed the help and also left the question", closing)
		}
		if focusedKey(frame.wizard.Form) != "vlan" {
			t.Fatalf("%s moved focus to %q", closing, focusedKey(frame.wizard.Form))
		}
	}
	frame.Update(tea.KeyPressMsg{Code: tea.KeyF1})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	frame.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if frame.quitPrompt {
		t.Fatal("the escape that closed the help counted as the first of two")
	}
}

var shiftTab = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}

func backableFrame(t *testing.T) (*Frame, *Wizard, chan error) {
	t.Helper()
	first := wizardForm(newPage(huh.NewInput().Key("first"))).steps(1, 1)
	frame := NewFrame(first, "")
	frame.Init()
	frame.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	return frame, first, beginRun(frame, first)
}

func beginRun(frame *Frame, wizard *Wizard) chan error {
	activeRunOutcome := make(chan error, 1)
	frame.Update(setWizardMsg{wizard: wizard, activeRunOutcome: activeRunOutcome})

	return activeRunOutcome
}

func reportedOutcome(activeRunOutcome chan error) (bool, error) {
	select {
	case outcome := <-activeRunOutcome:
		return true, outcome
	default:
		return false, nil
	}
}

func assertOutcome(t *testing.T, activeRunOutcome chan error, want error) {
	t.Helper()
	reported, outcome := reportedOutcome(activeRunOutcome)
	if !reported || !errors.Is(outcome, want) {
		t.Fatalf("outcome %v reported=%t, want %v", outcome, reported, want)
	}
}

func assertOpen(t *testing.T, frame *Frame, wizard *Wizard, activeRunOutcome chan error) {
	t.Helper()
	reported, outcome := reportedOutcome(activeRunOutcome)
	if frame.wizard != wizard || reported || wizard.wentBack || wizard.Form.State != huh.StateNormal {
		t.Fatalf("form finished on its own: shown=%t outcome=%v reported=%t wentBack=%t state=%v", frame.wizard == wizard, outcome, reported, wizard.wentBack, wizard.Form.State)
	}
}

func TestSingleBackFinishesTheFormOnce(t *testing.T) {
	frame, _, activeRunOutcome := backableFrame(t)
	_, back := frame.Update(shiftTab)
	finished := back()
	frame.Update(finished)
	assertOutcome(t, activeRunOutcome, ErrBack)
	frame.Update(finished)
	if reported, outcome := reportedOutcome(activeRunOutcome); reported {
		t.Fatalf("a repeated finish reported %v again", outcome)
	}
}

func TestRepeatedBackLeavesTheNextFormOpen(t *testing.T) {
	frame, _, activeRunOutcome := backableFrame(t)
	_, back := frame.Update(shiftTab)
	_, again := frame.Update(shiftTab)
	frame.Update(back())
	assertOutcome(t, activeRunOutcome, ErrBack)
	next := wizardForm(newPage(huh.NewInput().Key("next"))).steps(0, 2)
	nextOutcome := beginRun(frame, next)
	if again != nil {
		t.Error("a second back on the same form queued another finish")
		frame.Update(again())
	}
	assertOpen(t, frame, next, nextOutcome)
}

func TestBackThenSubmitLeavesTheNextFormOpen(t *testing.T) {
	frame, first, activeRunOutcome := backableFrame(t)
	_, back := frame.Update(shiftTab)
	submit := first.Form.NextGroup()
	frame.Update(back())
	assertOutcome(t, activeRunOutcome, ErrBack)
	next := wizardForm(newPage(huh.NewInput().Key("next"))).steps(0, 2)
	nextOutcome := beginRun(frame, next)
	frame.Update(submit())
	assertOpen(t, frame, next, nextOutcome)
}

func TestStaleFinishAfterSubmitLeavesTheNextFormOpen(t *testing.T) {
	frame, _, _ := backableFrame(t)
	_, back := frame.Update(shiftTab)
	frame.Update(back())
	middle := wizardForm(newPage(huh.NewInput().Key("middle"))).steps(1, 1)
	middleOutcome := beginRun(frame, middle)
	submit := middle.Form.NextGroup()
	frame.Update(submit())
	if _, lateBack := frame.Update(shiftTab); lateBack != nil {
		t.Error("a back after the submit queued another finish")
	}
	assertOutcome(t, middleOutcome, nil)
	if middle.wentBack || middle.Form.State != huh.StateCompleted {
		t.Fatalf("submit did not complete the form: wentBack=%t state=%v", middle.wentBack, middle.Form.State)
	}
	last := wizardForm(newPage(huh.NewInput().Key("last"))).steps(1, 1)
	lastOutcome := beginRun(frame, last)
	frame.Update(submit())
	assertOpen(t, frame, last, lastOutcome)
}

func TestLeavingReportsTheFormAborted(t *testing.T) {
	frame, _, activeRunOutcome := backableFrame(t)
	ctrlC := tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	frame.Update(ctrlC)
	_, cancel := frame.Update(ctrlC)
	frame.Update(cancel())
	assertOutcome(t, activeRunOutcome, huh.ErrUserAborted)
}

func TestSessionRunsBackThenSubmit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	input, keys := io.Pipe()
	helpOpenedOn := make(chan string, 1)
	session := NewSession("", input, io.Discard).Observe(func(event Event, question string) {
		if event == EventHelp {
			helpOpenedOn <- question
		}
	})
	defer session.Close()
	press := func(sequence string) {
		t.Helper()
		if _, err := io.WriteString(keys, sequence); err != nil {
			t.Fatal(err)
		}
	}
	first := wizardForm(newPage(huh.NewInput().Key("first"))).steps(1, 1)
	backed := make(chan error, 1)
	go func() { backed <- session.Run(ctx, first) }()
	press("\x1b[Z")
	if err := <-backed; !errors.Is(err, ErrBack) {
		t.Fatalf("shift+tab on the first field returned %v", err)
	}
	next := wizardForm(newPage(huh.NewInput().Key("next"))).steps(0, 2)
	submitted := make(chan error, 1)
	go func() { submitted <- session.Run(ctx, next) }()
	for shown := ""; shown != "next"; {
		press("?")
		shown = <-helpOpenedOn
		press("?")
	}
	press("\r")
	if err := <-submitted; err != nil {
		t.Fatalf("enter on the next form returned %v", err)
	}
}
