// Package audit records administrative actions as structured log events.
package audit

import (
	"context"
	"errors"
	"log/slog"
)

// Record logs one admin action: who (the peer uid of the admin socket, -1 if
// unknown), what, on which target, and the result. A context error means the
// caller gave up waiting while the operation may still be running, so the
// outcome is "pending", not "error".
func Record(log *slog.Logger, uid int, action, target string, err error) {
	attrs := []any{"audit", true, "actor_uid", uid, "action", action, "target", target}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		log.Info("admin action", append(attrs, "result", "pending", "error", err.Error())...)
		return
	}
	if err != nil {
		log.Warn("admin action", append(attrs, "result", "error", "error", err.Error())...)
		return
	}
	log.Info("admin action", append(attrs, "result", "ok")...)
}
