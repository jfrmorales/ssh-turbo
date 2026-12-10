package sshrunner

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jfrmorales/ssh-turbo/internal/config"
	"github.com/jfrmorales/ssh-turbo/internal/pycompat"
)

type blockPattern struct {
	re    *regexp.Regexp
	label string
}

const lead = `(?:^|[;&|]\s*)`

var readonlyBlockPatterns = []blockPattern{
	{regexp.MustCompile(lead + `(?:sudo\s+)?(?:rm|mv|cp|rmdir|mkdir|touch|chmod|chown|chgrp|ln|install|truncate|shred)\b`), "filesystem modification"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?(?:dd|mkfs(?:\.\w+)?|fdisk|parted|wipefs|mount|umount)\b`), "disk/mount operation"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?(?:shutdown|reboot|poweroff|halt|init\s+[06])\b`), "power/reboot operation"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?systemctl\s+(?:start|stop|restart|reload|enable|disable|mask|unmask|daemon-reload)\b`), "systemd state change"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?service\s+\S+\s+(?:start|stop|restart|reload)\b`), "service state change"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?(?:apt(?:-get)?|dnf|yum|pacman|zypper|apk|pip3?|npm)\s+(?:install|remove|purge|upgrade|dist-upgrade|autoremove|update)\b`), "package manager mutation"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?docker\s+(?:run|rm|rmi|stop|kill|restart|exec|compose\s+(?:up|down|restart|rm))\b`), "docker mutation"},
	{regexp.MustCompile(lead + `sed\s+[^|;\n]*-i\b`), "in-place sed edit"},
	{regexp.MustCompile(lead + `(?:sudo\s+)?tee\b`), "tee file write"},
}

// matchesRedirection emulates the pattern  (?:>>?)\s*(?!&[0-9]|/dev/null)\S+
// (RE2 has no lookahead), including the backtracking behaviour of the
// original: any ">>" matches, and a single ">" matches when the next
// non-blank token is not an fd duplication (&N) nor /dev/null.
func matchesRedirection(cmd string) bool {
	for i := 0; i < len(cmd); i++ {
		if cmd[i] != '>' {
			continue
		}
		if i+1 < len(cmd) && cmd[i+1] == '>' {
			return true
		}
		k := i + 1
		for k < len(cmd) {
			r, size := utf8.DecodeRuneInString(cmd[k:])
			if !pycompat.IsSpace(r) {
				break
			}
			k += size
		}
		if k >= len(cmd) {
			continue
		}
		rest := cmd[k:]
		if len(rest) >= 2 && rest[0] == '&' && rest[1] >= '0' && rest[1] <= '9' {
			continue
		}
		if strings.HasPrefix(rest, "/dev/null") {
			continue
		}
		return true
	}
	return false
}

// CheckReadonlyCommand returns a reason when host is read-only and the
// command looks mutating, or "" otherwise.
func CheckReadonlyCommand(host, command string, cfg config.Turbo) string {
	if !config.IsReadonlyHost(host, cfg.ReadonlyHosts) {
		return ""
	}
	for _, p := range readonlyBlockPatterns {
		if p.re.MatchString(command) {
			return blocked(host, p.label)
		}
	}
	if matchesRedirection(command) {
		return blocked(host, "shell output redirection")
	}
	return ""
}

func blocked(host, label string) string {
	return fmt.Sprintf("Blocked by read-only policy for host '%s' (%s).", host, label)
}
