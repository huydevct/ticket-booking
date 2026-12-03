//go:build !linux

package dbx

import "syscall"

// setUserTimeout: TCP_USER_TIMEOUT is Linux-only (production runs on Linux); keepalive still applies.
func setUserTimeout(_, _ string, _ syscall.RawConn) error { return nil }
