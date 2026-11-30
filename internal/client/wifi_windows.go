//go:build windows

package client

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

func currentWiFiSSID(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "netsh.exe", "wlan", "show", "interfaces").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: команда netsh wlan завершилась с ошибкой", ErrWiFiSSIDUnavailable)
	}
	for _, line := range strings.Split(string(output), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), ":")
		if found && strings.EqualFold(strings.TrimSpace(key), "SSID") {
			return normalizeWiFiSSID(value), nil
		}
	}
	return "", nil
}
