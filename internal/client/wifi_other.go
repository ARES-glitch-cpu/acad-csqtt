//go:build !linux && !windows

package client

import (
	"context"
	"fmt"
)

func currentWiFiSSID(context.Context) (string, error) {
	return "", fmt.Errorf("%w: эта ОС не поддерживается", ErrWiFiSSIDUnavailable)
}
