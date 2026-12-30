package agent

// recToggler is implemented by a Backend that records sessions itself and must
// honor the hub's per-machine recording switch (RecordConfig). The Windows
// ConPTY backend writes to the recording spool directly and implements it; the
// Unix tmux/screen backend records via the Recorder's observers and does not,
// so the RecordConfig handler's type assertion is a harmless no-op there.
type recToggler interface {
	SetRecording(bool)
}
