//go:build linux

package client

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

func currentWiFiSSID(ctx context.Context) (string, error) {
	if nmcli, err := exec.LookPath("nmcli"); err == nil {
		output, commandErr := exec.CommandContext(ctx, nmcli, "--terse", "--escape", "no", "--fields", "IN-USE,SSID", "device", "wifi").Output()
		if commandErr == nil {
			for _, line := range strings.Split(string(output), "\n") {
				line = strings.TrimSuffix(line, "\r")
				marker, ssid, found := strings.Cut(line, ":")
				if found && marker == "*" {
					return normalizeWiFiSSID(ssid), nil
				}
			}
			return "", nil
		}
	}
	if iwgetid, err := exec.LookPath("iwgetid"); err == nil {
		output, commandErr := exec.CommandContext(ctx, iwgetid, "-r").Output()
		if commandErr == nil {
			return normalizeWiFiSSID(string(output)), nil
		}
		if len(strings.TrimSpace(string(output))) == 0 {
			return "", nil
		}
	}
	return "", fmt.Errorf("%w: установите NetworkManager (nmcli) или wireless-tools (iwgetid)", ErrWiFiSSIDUnavailable)
}
