package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func call(t *testing.T, h http.Handler, method, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func waitFor(t *testing.T, h http.Handler, id, status string) map[string]any {
	t.Helper()
	for i := 0; i < 200; i++ {
		_, v := call(t, h, "GET", "/tasks/"+id, "")
		if v["status"] == status {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, v := call(t, h, "GET", "/tasks/"+id, "")
	t.Fatalf("task %s never reached %q: %v", id, status, v)
	return nil
}

func TestARiskyCallWaitsForAPersonAndThenRuns(t *testing.T) {
	s, err := newServer(t.TempDir(), 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	h := s.handler()

	code, v := call(t, h, "POST", "/tasks", `{"task":"Tell Ana her tickets are closed"}`)
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %v", code, v)
	}
	id := v["id"].(string)
	got := waitFor(t, h, id, "waiting_for_approval")
	if a, _ := got["approval"].(map[string]any); a["tool"] != "send_email" {
		t.Fatalf("approval: %v", got["approval"])
	}
	if code, _ := call(t, h, "POST", "/tasks/"+id+"/approval", `{"allow":true}`); code != http.StatusNoContent {
		t.Fatalf("approve: %d", code)
	}
	done := waitFor(t, h, id, "done")
	if !strings.Contains(done["output"].(string), "emailed her") {
		t.Fatalf("answer: %v", done["output"])
	}
	if code, _ := call(t, h, "POST", "/tasks/"+id+"/approval", `{"allow":true}`); code != http.StatusConflict {
		t.Fatalf("a second answer should be refused, got %d", code)
	}
}

func TestADenialIsToldToTheModelAndTheRunStillEnds(t *testing.T) {
	s, _ := newServer(t.TempDir(), 10, time.Minute)
	defer s.close()
	h := s.handler()
	_, v := call(t, h, "POST", "/tasks", `{"task":"x"}`)
	id := v["id"].(string)
	waitFor(t, h, id, "waiting_for_approval")
	call(t, h, "POST", "/tasks/"+id+"/approval", `{"allow":false,"reason":"not today"}`)
	waitFor(t, h, id, "done")
}

func TestARunCutOffByARestartResumesAndAsksAgain(t *testing.T) {
	dir := t.TempDir()
	first, _ := newServer(dir, 10, time.Minute)
	_, v := call(t, first.handler(), "POST", "/tasks", `{"task":"Tell Ana"}`)
	id := v["id"].(string)
	waitFor(t, first.handler(), id, "waiting_for_approval")
	first.close() // the service stops while the approval is open

	second, _ := newServer(dir, 10, time.Minute)
	defer second.close()
	if err := second.resumeUnfinished(); err != nil {
		t.Fatal(err)
	}
	h := second.handler()
	waitFor(t, h, id, "waiting_for_approval")
	call(t, h, "POST", "/tasks/"+id+"/approval", `{"allow":true}`)
	waitFor(t, h, id, "done")
}

func TestBadRequestsAreRefused(t *testing.T) {
	s, _ := newServer(t.TempDir(), 10, time.Minute)
	defer s.close()
	h := s.handler()
	if code, _ := call(t, h, "POST", "/tasks", `{"task":"  "}`); code != http.StatusBadRequest {
		t.Errorf("empty task: %d", code)
	}
	if code, _ := call(t, h, "GET", "/tasks/nope", ""); code != http.StatusNotFound {
		t.Errorf("unknown task: %d", code)
	}
	if code, _ := call(t, h, "POST", "/tasks/nope/approval", `{"allow":true}`); code != http.StatusNotFound {
		t.Errorf("approval for an unknown task: %d", code)
	}
}
