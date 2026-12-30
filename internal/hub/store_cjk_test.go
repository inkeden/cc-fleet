package hub

import "testing"

// TestSearchRecordingCJK checks that CJK substrings match (the FTS tokenizer
// otherwise treats a run of Chinese as one token).
func TestSearchRecordingCJK(t *testing.T) {
	dir := t.TempDir()
	d, err := openDB(dir + "/fleet.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	id, err := d.insertRecording("u", "m", "tmux:a", "a", 1, 80, 24, dir+"/a.cast.gz")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.insertRecFTS(id, 1000, "中文录制 hello world"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		q    string
		want bool
	}{
		{"中文", true},    // leading substring
		{"录制", true},    // interior substring
		{"中文录制", true},  // full word
		{"hello", true}, // ascii word
		{"世界", false},   // absent
	}
	for _, c := range cases {
		hits, err := d.searchRecording(id, c.q)
		if err != nil {
			t.Fatalf("q=%q: %v", c.q, err)
		}
		if got := len(hits) > 0; got != c.want {
			t.Errorf("q=%q: matched=%v, want %v (hits=%v)", c.q, got, c.want, hits)
		}
	}
}
