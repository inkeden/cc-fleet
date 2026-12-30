package discover

import (
	"context"
	"encoding/json"
	"os"
	"testing"
)

func TestManualDump(t *testing.T) {
	if os.Getenv("CCF_DUMP") == "" {
		t.Skip()
	}
	s, _ := Discover(context.Background(), Options{NoScreenPreview: os.Getenv("CCF_NOSP") != ""})
	b, _ := json.MarshalIndent(s, "", " ")
	t.Log(string(b))
}
