package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
)

func TestRecord(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	Record(log, 1000, "swap", "chat", nil)
	Record(log, 1000, "activate", "a", errors.New("does not fit"))
	dec := json.NewDecoder(&buf)
	var ok, failed map[string]any
	if err := dec.Decode(&ok); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&failed); err != nil {
		t.Fatal(err)
	}
	if ok["audit"] != true || ok["actor_uid"] != float64(1000) || ok["action"] != "swap" || ok["target"] != "chat" || ok["result"] != "ok" {
		t.Errorf("ok event = %v", ok)
	}
	if failed["result"] != "error" || failed["error"] != "does not fit" || failed["level"] != "WARN" {
		t.Errorf("failed event = %v", failed)
	}
}

func TestRecordPendingOnContextError(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	Record(log, 1000, "swap", "chat", context.DeadlineExceeded)
	var ev map[string]any
	if err := json.Unmarshal(buf.Bytes(), &ev); err != nil {
		t.Fatal(err)
	}
	if ev["result"] != "pending" || ev["level"] != "INFO" {
		t.Errorf("event = %v", ev)
	}
}
