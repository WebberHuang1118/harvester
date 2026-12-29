package restic

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUploadReceipt(t *testing.T) {
	id := strings.Repeat("a", 64)
	summary := `{"message_type":"summary","snapshot_id":"` + id + `"}`
	for _, tc := range []struct {
		name, output string
		code         int
	}{
		{"valid", summary, 0},
		{"duplicate", summary + "\n" + summary, 0},
		{"partial", summary, 3},
		{"invalid", strings.ReplaceAll(summary, id, "abc"), 0},
		{"missing", `{"message_type":"status"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "receipt")
			fake := fmt.Sprintf(`fake() {
    if [ "$1" = unlock ]; then return 0; fi
    printf '%%s\n' %s
    return %d
}
`, shellQuote(tc.output), tc.code)
			out, err := runShell(t, fake+UploadCommand("fake", "reader", "disk", nil, "attempt", file))
			data, readErr := os.ReadFile(file)
			if tc.name != "valid" {
				require.Error(t, err, out)
				require.ErrorIs(t, readErr, os.ErrNotExist)
				return
			}
			require.NoError(t, err, out)
			require.NoError(t, readErr)
			require.JSONEq(t, `{"version":1,"snapshotID":"`+id+`","attempt":"attempt"}`, string(data))
		})
	}
}

func TestSplitBackup(t *testing.T) {
	lr := newLocalRestic(t)
	cmd := shellQuote(lr.binary) + " --no-cache"
	tags := []string{"ns=default", "vmb=split", "sn=disk"}
	file := filepath.Join(t.TempDir(), "receipt")
	readerCalls := filepath.Join(t.TempDir(), "reads")
	reader := "sh -c " + shellQuote("echo read >> "+shellQuote(readerCalls)+"; printf disk-data")
	out, err := runShell(t, UploadCommand(cmd, reader, "disk", tags, "first", file))
	require.NoError(t, err, out)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	var receipt struct {
		SnapshotID string `json:"snapshotID"`
	}
	require.NoError(t, json.Unmarshal(data, &receipt))
	require.Len(t, receipt.SnapshotID, 64)
	require.JSONEq(t, "[]", string(lr.run("", "snapshots", "--json", "--tag", completedTags(tags))))
	script := TagCommand(cmd, tags, "first", receipt.SnapshotID)
	for range 2 {
		out, err = runShell(t, script)
		require.NoError(t, err, out)
	}
	out, err = runShell(t, TagCommand(cmd, tags, "first", strings.Repeat("b", 64)))
	require.Error(t, err, out)
	require.Equal(t, "disk-data", string(lr.run("", "dump", "--tag", completedTags(tags), "latest", "/disk")))
	reads, err := os.ReadFile(readerCalls)
	require.NoError(t, err)
	require.Equal(t, "read\n", string(reads))
}

func TestTagRequiresUniqueCompletion(t *testing.T) {
	id := strings.Repeat("a", 64)
	complete := fmt.Sprintf(`{"id":"%s","original":"%s","tags":["sn=volume","harvester-attempt=test","harvester-complete"]}`, strings.Repeat("b", 64), id)
	other := strings.ReplaceAll(complete, strings.Repeat("b", 64), strings.Repeat("c", 64))
	for _, tc := range []struct {
		name, output string
		code         int
		valid        bool
	}{
		{"completed", "[" + complete + "]", 0, true},
		{"missing", "[]", 0, false},
		{"failed query", "[" + complete + "]", 12, false},
		{"unrelated", "[" + strings.ReplaceAll(complete, id, strings.Repeat("c", 64)) + "]", 0, false},
		{"multiple", "[" + complete + "," + other + "]", 0, false},
		{"wrong volume", "[" + strings.ReplaceAll(complete, "sn=volume", "sn=other") + "]", 0, false},
		{"multiple responses", "[" + complete + "]\n[" + other + "]", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			script := fakeCommand(calls, 0, tc.code, "printf '%s\\n' "+shellQuote(tc.output))
			out, err := runShell(t, script+TagCommand("fake", []string{"sn=volume"}, "test", id))
			if tc.valid {
				require.NoError(t, err, out)
			} else {
				require.Error(t, err, out)
			}
			log, err := os.ReadFile(calls)
			require.NoError(t, err)
			require.NotContains(t, string(log), "tag --add")
		})
	}
}
