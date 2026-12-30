package record

import (
	"bytes"
	"strings"

	"ccfleet/internal/discover"
)

// Codex's external `notify` hook only ever fires agent-turn-complete, never for
// approvals (upstream limitation, OpenAI codex issues #11808 / #14813). So the
// only machine-side signal that a Codex session is blocked waiting for the user
// to approve a command or edit is the OSC 9 desktop notification Codex emits via
// its built-in `tui.notifications` (notification_method = "osc9"). The recorder
// already observes every session's raw output through tmux control mode, which
// passes OSC 9 through verbatim (confirmed: both BEL- and ST-terminated forms
// arrive in %output), so we tee that stream for Codex sessions and map an
// approval-looking OSC 9 to a waiting_approval SessionEvent.
//
// This is a heuristic, by necessity:
//   - It only works while recording is on (the output tap) and the user has
//     Codex configured to emit OSC 9 notifications.
//   - The OSC 9 body text is Codex-version-dependent; osc9IsApproval matches
//     conservatively so a miss (no button) is far likelier than a false arm.
//   - screen has no equivalent passthrough guarantee; tmux is the verified path.

const (
	osc9Max      = 4096 // abort a sequence with no terminator within this many bytes
	osc9DetailLn = 200  // truncate the body carried to the session page
)

// osc9Start is the escape that opens an OSC 9 notification: ESC ] 9 ;
var osc9Start = []byte{0x1b, ']', '9', ';'}

// osc9Scanner extracts complete OSC 9 notification sequences from a session's
// output byte stream (fed in arbitrary chunks) and calls onApproval with the
// notification text when the text looks like an approval request. It keeps a
// small bounded buffer so a sequence split across chunks is still recognised.
type osc9Scanner struct {
	id  string
	on  func(session, detail string)
	buf []byte
}

func newOSC9Scanner(session string, on func(session, detail string)) *osc9Scanner {
	return &osc9Scanner{id: session, on: on}
}

// feed consumes a chunk of session output. It never blocks and never retains an
// unbounded amount of data.
func (s *osc9Scanner) feed(data []byte) {
	if s.on == nil || len(data) == 0 {
		return
	}
	s.buf = append(s.buf, data...)
	for {
		i := bytes.Index(s.buf, osc9Start)
		if i < 0 {
			// No start marker. Keep only a short tail that might be the split
			// prefix of a start marker straddling the next chunk.
			if n := len(osc9Start) - 1; len(s.buf) > n {
				s.buf = append(s.buf[:0], s.buf[len(s.buf)-n:]...)
			}
			return
		}
		body := s.buf[i+len(osc9Start):]
		end, termLen := osc9Terminator(body)
		if end < 0 {
			// Incomplete sequence. If it has already grown past the cap without a
			// terminator, give up on this start marker and look past it.
			if len(body) > osc9Max {
				s.buf = append(s.buf[:0], body[osc9Max:]...)
				continue
			}
			s.buf = append(s.buf[:0], s.buf[i:]...) // keep from the start marker
			return
		}
		text := string(body[:end])
		if osc9IsApproval(text) {
			s.on(s.id, discover.Truncate(strings.TrimSpace(text), osc9DetailLn))
		}
		s.buf = append(s.buf[:0], body[end+termLen:]...) // advance past the sequence
	}
}

// osc9Terminator returns the index of the first OSC terminator in body and its
// length: BEL (0x07, len 1) or ST (ESC \, len 2), whichever comes first. It
// returns -1 when neither is present yet.
func osc9Terminator(body []byte) (idx, termLen int) {
	bel := bytes.IndexByte(body, 0x07)
	st := -1
	for j := 0; j+1 < len(body); j++ {
		if body[j] == 0x1b && body[j+1] == 0x5c {
			st = j
			break
		}
	}
	switch {
	case bel < 0 && st < 0:
		return -1, 0
	case st < 0 || (bel >= 0 && bel < st):
		return bel, 1
	default:
		return st, 2
	}
}

// osc9ApprovalPrefixes are the openings of Codex's built-in approval-requested
// notification bodies, taken from the Codex source (codex-rs/tui/src/chatwidget/
// notifications.rs, Notification::display):
//
//	ExecApprovalRequested  -> "Approval requested: <command>"
//	ElicitationRequested   -> "Approval requested by <server>"
//	EditApprovalRequested  -> "Codex wants to edit <path | N files>"
//
// Every approval body begins with one of these. Matching on the prefix (not a
// bare word anywhere) keeps a turn-complete notification — whose body is the
// assistant's reply preview and could mention "approved" or "permissions" —
// from arming a real keystroke. Plan-mode-prompt ("Plan mode prompt: …") and
// async-question ("Question: …") are deliberately excluded: they are attention
// events, not an approve/deny the Enter/Escape mapping fits.
//
// If Codex changes this wording, a detection simply stops (no button; terminal
// and key bar still work) rather than misfiring. Update this list to match.
var osc9ApprovalPrefixes = []string{
	"approval requested",
	"codex wants to edit",
}

func osc9IsApproval(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	for _, p := range osc9ApprovalPrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}
