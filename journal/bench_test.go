package journal

import (
	"path/filepath"
	"testing"

	"github.com/Vasant18/wayne"
)

// BenchmarkAppend is the cost of one durable record: a line written and
// fsynced before Append returns.
func BenchmarkAppend(b *testing.B) {
	j, err := Open(filepath.Join(b.TempDir(), "run.wal"))
	if err != nil {
		b.Fatal(err)
	}
	defer j.Close()
	rec := wayne.Record{Type: wayne.RecordCallFinished, ToolUseID: "c1", Tool: "echo"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := j.Append(rec); err != nil {
			b.Fatal(err)
		}
	}
}
