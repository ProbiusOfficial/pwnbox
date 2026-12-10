// Package portutil provides shared port-publish spec parsing for host and guest binaries.
package portutil

import (
	"fmt"
	"strconv"
	"strings"
)

// ParsePortPublish parses a Docker-style port spec like "8080:80" or "8080:80/tcp".
// Returns hostPort, containerPort, proto (default "tcp").
func ParsePortPublish(s string) (hostPort, containerPort int, proto string, err error) {
	return parsePortPublish(s, false)
}

// ParsePortPublishAllowAuto is ParsePortPublish but permits hostPort 0 (auto-assign).
func ParsePortPublishAllowAuto(s string) (hostPort, containerPort int, proto string, err error) {
	return parsePortPublish(s, true)
}

func parsePortPublish(s string, allowAutoHostPort bool) (hostPort, containerPort int, proto string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, "", fmt.Errorf("empty port spec")
	}
	proto = "tcp"
	if i := strings.LastIndex(s, "/"); i > 0 {
		proto = strings.ToLower(strings.TrimSpace(s[i+1:]))
		s = strings.TrimSpace(s[:i])
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, 0, "", fmt.Errorf("expected host:container")
	}
	hp, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, "", err
	}
	cp, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, "", err
	}
	minHost := 1
	if allowAutoHostPort {
		minHost = 0
	}
	if hp < minHost || hp > 65535 || cp <= 0 || cp > 65535 {
		return 0, 0, "", fmt.Errorf("invalid port range")
	}
	return hp, cp, proto, nil
}
