// Package audit records administrative actions as structured log events.
package audit

import "log/slog"

// Record logs one admin action: who (the peer uid of the admin socket, -1 if
// unknown), what, on which target, and the result.
func Record(log *slog.Logger, uid int, action, target string, err error) {
	attrs := []any{"audit", true, "actor_uid", uid, "action", action, "target", target}
	if err != nil {
		log.Warn("admin action", append(attrs, "result", "error", "error", err.Error())...)
		return
	}
	log.Info("admin action", append(attrs, "result", "ok")...)
}
