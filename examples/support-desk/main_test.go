package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestTheSmallRefundIsApprovedAndTheLargeOneIsNot(t *testing.T) {
	var out bytes.Buffer
	if err := run(&out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"status: done",
		"refunded in total: $20",
		"approval for refund: approved",
		"approval for refund: denied",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}
