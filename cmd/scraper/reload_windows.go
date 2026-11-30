//go:build windows

package main

import "context"

func watchReloadSignal(_ context.Context, _ func()) {
	// SIGHUP is not used on Windows; hot-reload is triggered via Telegram /reload.
}
