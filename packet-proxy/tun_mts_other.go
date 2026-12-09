//go:build !windows

package main

import (
	"context"
	"errors"
)

func runMTSProxyTUNMode(ctx context.Context, cancel context.CancelFunc, upstreamSocks, socks, web, bypassIP, dns string, maxStreams int, controller *proxyController) error {
	return errors.New("встроенный TUN для MTS Link сейчас поддерживается только в Windows")
}

func recoverMtsTunState() (bool, error) {
	return false, nil
}

func recoverMtsTunStateOnlyIfOrphaned() error {
	return errors.New("встроенный TUN для MTS Link сейчас поддерживается только в Windows")
}
