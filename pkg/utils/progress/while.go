// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package progress

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const (
	clearRow = "\033[2K\r"
	rowUp    = "\033[F"
)

// touchPrompt is hedged: a key that needs no touch, or was touched just now, doesn't blink.
const touchPrompt = "👉 Touch your YubiKey if it blinks, to "

type row struct{ text string }

// The rows a run without a bar shows about the work under way: While's line first, then the note
// and the touch lines. The cursor stays at the end of the last one.
var waiting struct {
	sync.Mutex
	w    io.Writer
	rows []*row

	// running is set during a While. note is its row for notes, if it has one.
	running bool
	note    *row
}

// While says what work is doing, and erases that once it's done.
func While(w io.Writer, text string, work func()) {
	waiting.Lock()
	showRows()
	waiting.w, waiting.running, waiting.note = w, true, nil
	showRows(&row{inProgressGlyph + text})
	waiting.Unlock()

	defer func() {
		waiting.Lock()
		defer waiting.Unlock()
		showRows()
		waiting.running = false
	}()
	work()
}

// Note says why the work under way takes longer: on the bar's spinner, under While's line, or on a
// line of its own. Each note replaces the one before it. Clear the last with done.
func Note(ctx context.Context, text string) (done func()) {
	if bar := FromCtx(ctx); bar != nil && bar.bar != nil {
		bar.Caption(text)
		return func() { bar.Caption("") }
	}

	waiting.Lock()
	defer waiting.Unlock()
	if !waiting.running {
		touches := waiting.rows
		showRows()
		_, _ = fmt.Fprintln(os.Stderr, substepIndent+text)
		showRows(touches...)
		return func() {}
	}
	rows := rowsWithout(waiting.note)
	waiting.note = fittedRow(text)
	showRows(append(rows, waiting.note)...)
	return func() {}
}

// touchWithoutBar asks for a touch under While's line, or on a line of its own, until release.
func touchWithoutBar(reason string) (release func()) {
	// A bar that ctx doesn't carry still redraws its spinner on this row.
	if runningBar() != nil || !detectYubiKeyInAgent() {
		return func() {}
	}

	waiting.Lock()
	defer waiting.Unlock()
	if len(waiting.rows) == 0 {
		waiting.w = os.Stderr
	}
	touch := fittedRow(touchPrompt + reason)
	showRows(append(rowsWithout(nil), touch)...)

	return func() {
		waiting.Lock()
		defer waiting.Unlock()
		showRows(rowsWithout(touch)...)
	}
}

// fittedRow is an indented row that can't wrap, as erasing it takes one row.
func fittedRow(text string) *row {
	return &row{substepIndent + fitCaption(text, ui.TerminalWidth())}
}

// rowsWithout is a copy of the rows on screen, less the given one. Call it with waiting locked.
func rowsWithout(gone *row) []*row {
	return slices.DeleteFunc(slices.Clone(waiting.rows), func(r *row) bool { return r == gone })
}

// showRows replaces the rows on screen, from the first that differs. Call it with waiting locked.
func showRows(rows ...*row) {
	same := 0
	for same < min(len(rows), len(waiting.rows)) && rows[same] == waiting.rows[same] {
		same++
	}

	var out strings.Builder
	for i := len(waiting.rows) - 1; i >= same; i-- {
		out.WriteString(clearRow)
		if i > 0 {
			out.WriteString(rowUp)
		}
	}
	for i := same; i < len(rows); i++ {
		if i > 0 {
			out.WriteString("\n")
		}
		out.WriteString(rows[i].text)
	}
	waiting.rows = rows
	if out.Len() > 0 {
		_, _ = fmt.Fprint(waiting.w, out.String())
	}
}
