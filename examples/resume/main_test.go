package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestAnInterruptedRunResumesAndTheInvoiceGoesOutOnce(t *testing.T) {
	var out bytes.Buffer
	if err := run(&out, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"status: failed", "status: done", "invoices sent: 1", "reports built: 2"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}
