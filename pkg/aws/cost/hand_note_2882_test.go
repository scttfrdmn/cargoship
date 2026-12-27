package cost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #2882: validateNote refused every character unicode.IsPrint doesn't
// take, which is the space separators but U+0020 (a no-break space, an
// ideographic space) and the format characters (the zero-width joiner of
// an emoji), and said the note held "a newline, a tab or a control
// character", which it didn't. It is the rule a stored note is read by as
// well as the one a new one is given by: each ledger read validates every
// entry, and finds one it refuses corrupt. So a note a v0.56.0 wrote with
// such a character would have v0.52.0 to v0.55.0 find the whole ledger
// corrupt. A stored note now holds any character but a control character,
// a line or paragraph separator, or a bidirectional override or isolate;
// a new one holds no character those releases refuse, until they are no
// longer in use; and either refusal names the character by its code point.

// The notes #2882 gives, which no release before v0.56.0 reads.
const (
	noteNBSP        = "data moved\u00a0to cold"
	noteZWJEmoji    = "scientist \U0001F469\u200d\U0001F52C moved it"
	noteIdeographic = "移動\u3000済み"
)

// TestValidateNote_AStoredNoteHoldsAnyCharacterThatPrintsAsText: the rule
// a stored note is read by. It takes a note of text in any script, with any
// space separator and any format character, and refuses, naming it by code
// point and place, a character that would act on a terminal or reorder the
// line: a C0 or C1 control (DEL too), U+2028, U+2029, and the bidirectional
// embeddings, overrides and isolates. A note of only spaces and format
// characters says nothing, and is empty.
func TestValidateNote_AStoredNoteHoldsAnyCharacterThatPrintsAsText(t *testing.T) {
	for name, note := range map[string]string{
		"a no-break space":            noteNBSP,
		"a ZWJ emoji":                 noteZWJEmoji,
		"an ideographic space":        noteIdeographic,
		"a narrow no-break space":     "10\u202fGB",
		"a zero-width non-joiner":     "می\u200cخواهم",
		"a soft hyphen":               "re\u00adattributed",
		"a flag of tag characters":    "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F moved",
		"a byte order mark inside":    "moved\ufeff it",
		"a left-to-right mark":        "moved \u200eit",
		"combining marks":             "cafe\u0301",
		"ASCII":                       "deleted with the bucket's console",
		"a variation selector":        "\u2764\ufe0f moved",
		"500 characters, one a space": strings.Repeat("é", 499) + "\u00a0",
	} {
		t.Run("takes "+name, func(t *testing.T) {
			assert.NoError(t, validateNote(note))
		})
	}
	for name, tc := range map[string]struct{ note, want string }{
		"ESC":                       {"a\x1bb", "its note holds U+001B, a control character, at character 2"},
		"a newline":                 {"a\nb", "its note holds U+000A, a control character, at character 2"},
		"a tab":                     {"\tb", "its note holds U+0009, a control character, at character 1"},
		"DEL":                       {"ab\x7f", "its note holds U+007F, a control character, at character 3"},
		"the C1 CSI":                {"移\u009b2J", "its note holds U+009B, a control character, at character 2"},
		"NEL":                       {"a\u0085b", "its note holds U+0085, a control character, at character 2"},
		"a line separator":          {"a\u2028b", "its note holds U+2028, a line separator, at character 2"},
		"a paragraph separator":     {"a\u2029b", "its note holds U+2029, a paragraph separator, at character 2"},
		"a right-to-left override":  {"cost \u202e0001$", "its note holds U+202E, a bidirectional embedding or override, at character 6"},
		"a left-to-right embedding": {"\u202aab", "its note holds U+202A, a bidirectional embedding or override, at character 1"},
		"a right-to-left isolate":   {"ab\u2067c", "its note holds U+2067, a bidirectional isolate, at character 3"},
		"a pop directional isolate": {"ab\u2069", "its note holds U+2069, a bidirectional isolate, at character 3"},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			err := validateNote(tc.note)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "a newline, a tab or a control character", "it names the one it holds")
		})
	}
	for name, note := range map[string]string{
		"nothing":                      "",
		"a space":                      " ",
		"a no-break space":             "\u00a0",
		"an ideographic space":         "\u3000 \u3000",
		"a zero-width space":           "\u200b",
		"a zero-width joiner":          "\u200d",
		"spaces and format characters": " \u200b\u00a0\ufeff ",
	} {
		t.Run("finds empty "+name, func(t *testing.T) {
			err := validateNote(note)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "its note is empty")
		})
	}
}

// TestValidateNewNote_HoldsNoCharacterAnOlderReleaseRefuses: a note given
// now must also be one v0.52.0 to v0.55.0 read, since they refuse a ledger
// that holds one they don't, and say it is corrupt: so no character
// unicode.IsPrint doesn't take. The refusal names the character and what
// to give instead. A note validateNote refuses, newValidateNote refuses
// for its reason.
func TestValidateNewNote_HoldsNoCharacterAnOlderReleaseRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ note, want string }{
		"a no-break space":      {noteNBSP, "its note holds U+00A0, a space other than U+0020, at character 11"},
		"an ideographic space":  {noteIdeographic, "its note holds U+3000, a space other than U+0020, at character 3"},
		"a ZWJ emoji":           {noteZWJEmoji, "its note holds U+200D, a format character, at character 12"},
		"a control character":   {"a\x1bb", "its note holds U+001B, a control character, at character 2"},
		"only a no-break space": {"\u00a0", "its note is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			err := validateNewNote(tc.note)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	err := validateNewNote(noteNBSP)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "before v0.56.0 would find the budget store's ledger corrupt")
	assert.Contains(t, err.Error(), "type U+0020 for a space")
	for _, note := range []string{"deleted with the bucket's console", "移動済み", "café", "\U0001F52C moved it", "cafe\u0301"} {
		assert.NoError(t, validateNewNote(note), "%q", note)
	}
}

// TestAccrualLedger_ReadsANoteANewerReleaseMayWrite: a ledger that holds a
// note with a no-break space, an ideographic space or a ZWJ emoji is read,
// from a file as from S3, not found corrupt: so a later release that lets a
// note hold them leaves v0.56.0 able to read what it writes.
func TestAccrualLedger_ReadsANoteANewerReleaseMayWrite(t *testing.T) {
	for _, note := range []string{noteNBSP, noteZWJEmoji, noteIdeographic} {
		t.Run(note, func(t *testing.T) {
			e := girEntry()
			c := handCloseOf(HandClose, handTime, "")
			c.Hand.Note = note
			e.Closes = []AccrualClose{c}
			y := continuationOf(girEntry(), "q", handTime)
			y.ID, y.Hand.Note = "y-other", note
			require.NoError(t, e.Validate())
			require.NoError(t, y.Validate())

			data, err := encodeAccrualDoc([]AccrualEntry{e, y}, nil)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "accrual.json")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			l, _, _, err := readAccrualFile(path)
			require.NoError(t, err)
			require.Len(t, l.Entries, 2)
			for _, got := range l.Entries {
				if got.ID == "y-other" {
					assert.Equal(t, note, got.Hand.Note)
				} else {
					assert.Equal(t, note, got.Closes[0].Hand.Note)
				}
			}
		})
	}
}

// TestHandAndAttribute_NameTheCharacterANewNoteCantHold: budget entry
// close and reattribute, and reconcile --attribute, refuse a note with a
// no-break space as a usage error that names U+00A0, and change nothing.
func TestHandAndAttribute_NameTheCharacterANewNoteCantHold(t *testing.T) {
	for _, op := range []HandOp{HandClose, HandReattribute} {
		t.Run(string(op), func(t *testing.T) {
			req := handReq(op)
			req.Note = noteNBSP
			l := AccrualLedger{Entries: []AccrualEntry{girEntry()}}
			before := l.clone()
			_, _, _, err := planHand(l, req, handRan, handAll)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrHandChange), "a usage error: %v", err)
			assert.Contains(t, err.Error(), "--note: its note holds U+00A0, a space other than U+0020, at character 11")
			assert.Equal(t, before, l, "nothing is changed")
		})
	}
	t.Run("reconcile --attribute", func(t *testing.T) {
		entries, listings := uncountedAt(reconcileAt)
		req := attributeReq(listings, daysBefore(5))
		req.At, req.Note = reconcileAt, noteZWJEmoji
		_, _, err := planReconcile(AccrualLedger{Entries: entries}, req, testOpen, nil)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrAttribute), "a usage error: %v", err)
		assert.Contains(t, err.Error(), "--note: its note holds U+200D, a format character, at character 12")
	})
}
