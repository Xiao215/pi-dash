package policy

import (
	"slices"
	"strings"
	"testing"
)

func TestLookingRunsWithoutAsking(t *testing.T) {
	cmds := []string{
		"df -h", "free -m", "cat /var/log/syslog", "journalctl -u pi-dash -n 200 --no-pager",
		"docker logs --tail 200 discord-bot", "docker ps -a", "docker compose -f x.yml ps",
		"systemctl status pi-dash", "systemctl --user list-timers", "apt list --upgradable",
		"du -sh /var/* | sort -h | tail -5", "grep -c 'error$' /var/log/syslog", "ip -br addr",
		"nmcli -t -f IN-USE,SSID dev wifi list", "git -C ~/services/bot log --oneline -5",
		"vcgencmd get_throttled", "tailscale status", "ss -ltnp", "find /var/log -name '*.gz'",
		"top -bn1 | head -20", "date +%s", "hostname -I", "ls -la ~/services", "dpkg -l | grep docker",
		"/usr/bin/df -h", "docker stats --no-stream", "nmcli", "ip route get 1.1.1.1",
		"apt list --upgradable 2>/dev/null", "journalctl -n 50 2>&1 | grep -i error", "ls x >/dev/null",
		"sed -n 90,160p /home/x/pidash/system.py", "sed -n '1,5p' f", "sed -n '$p' f", "sed -n -e 3p f",
	}
	for _, cmd := range cmds {
		if res := Classify(cmd); res.Kind != "read" {
			t.Errorf("Classify(%q) = %+v, want read", cmd, res)
		}
	}
}

func TestChangesAndTricksWaitForYou(t *testing.T) {
	cmds := []string{
		"cat x; rm -rf /", "cat x && reboot", "cat x || reboot", "ls > /etc/passwd", "cat < x",
		"ls &", "echo $(reboot)", "echo `reboot`", `echo "$HOME"`, "ls\nreboot", "ls\rreboot",
		"find / -exec rm {} +", "find / -delete", "git -c core.pager=sh log", "git push",
		"git diff --output=/etc/x", "journalctl -f", "journalctl -fu x", "journalctl --vacuum-size=1M",
		"sed -i s/a/b/ f", `awk 'BEGIN{system("reboot")}'`, "systemctl start x", "systemctl restart x",
		"docker compose config", "docker rm x", "docker logs -f x", "docker stats",
		"nmcli --show-secrets connection show home", "nmcli -s c show home", "nmcli networking off",
		"nmcli dev disconnect wlan0", "sudo cat /etc/shadow", "cat .env", "cat ~/services/bot/.env",
		"cat /etc/pi-dash/config.toml", "cat ~/.ssh/id_ed25519", "tail -f x", "sort -o out in",
		"uniq in out", "date -s 2020-01-01", "hostname evil", "ip link set wlan0 down", "curl x",
		"./script.sh", "/tmp/x", "FOO=1 ls", "tailscale down", "apt-get install x", "rm x",
		"echo 'unclosed", "", "ss -K dst 1.2.3.4", "dmesg -C", "crontab -r", "git branch -D main",
		"tee /etc/x", "cat x | sh", "python3 -c 'print(1)'", "dpkg -i x.deb", "ls 2>/tmp/x",
		"ls >/dev/null; reboot", "ls >& /tmp/x", "ls > /dev/null2",
		"sed -n 1w/tmp/x f", "sed -n 1e f", "sed 1,5p f", "sed -n -f script f", "sed -ni 1p f",
		"sed -n 1,5p ~/.env",
	}
	for _, cmd := range cmds {
		if res := Classify(cmd); res.Kind == "read" {
			t.Errorf("Classify(%q) = read, want change/blocked", cmd)
		}
	}
}

func TestEmptyAndHugeCommandsBlocked(t *testing.T) {
	for _, cmd := range []string{"   ", "ls " + strings.Repeat("a", 5000), "ls \x00"} {
		if res := Classify(cmd); res.Kind != "blocked" {
			t.Errorf("Classify(%q) = %s, want blocked", cmd[:min(20, len(cmd))], res.Kind)
		}
	}
}

func TestLabelsAndReason(t *testing.T) {
	checks := []struct {
		cmd   string
		label string
	}{
		{"sudo apt-get -y full-upgrade", "Runs as root"},
		{"sudo systemctl reboot", "Restarts the Pi"},
		{"sudo poweroff", "Turns the Pi off"},
		{"sudo systemctl restart tailscaled", "May cut your connection"},
		{"sudo ip link set wlan0 down", "May cut your connection"},
		{"cat ~/services/bot/.env", "May show secrets"},
	}
	for _, tc := range checks {
		lbls := Classify(tc.cmd).Labels
		if !slices.Contains(lbls, tc.label) {
			t.Errorf("Classify(%q).Labels = %v, want %q", tc.cmd, lbls, tc.label)
		}
	}
	if len(Classify("docker restart bot").Labels) != 0 {
		t.Errorf("unexpected labels for docker restart bot")
	}
	if !strings.Contains(Classify("ls; reboot").Reason, "chains") {
		t.Errorf("expected 'chains' in reason")
	}
	if !strings.Contains(Classify("rm x").Reason, "rm") {
		t.Errorf("expected 'rm' in reason")
	}
}

func TestRedactSecrets(t *testing.T) {
	bot := strings.Join([]string{"MTA5ODc2NTQzMjEwOTg3NjU0", "GhIjKl", "abcdefghijklmnopqrstuvwxyz0123"}, ".")
	github := "ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123456789"
	jwt := strings.Join([]string{"eyJhbGciOiJIUzI1NiJ9", "eyJzdWIiOiIxMjM0NTY3ODkwIn0", "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"}, ".")
	key := "-----BEGIN OPENSSH " + "PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH " + "PRIVATE KEY-----"
	samples := map[string]string{
		"DISCORD_TOKEN=" + bot:                                     "MTA5ODc2NTQzMjEwOTg3NjU0",
		"api_key: sk-ant-api03-abcdefghijklmnop":                   "abcdefghijklmnop",
		"https://discord.com/api/webhooks/123456/AbCdEf_token-xyz": "AbCdEf_token-xyz",
		`{"password": "hunter22"}`:                                 "hunter22",
		"Authorization: Bearer abc.def.ghi":                        "abc.def.ghi",
		"postgres://bot:s3cr3tpass@db:5432/x":                      "s3cr3tpass",
		"GITHUB_TOKEN=" + github:                                   github,
		"TS_AUTHKEY=tskey-auth-kAbCdEf1234-xyz":                    "kAbCdEf1234",
		key:                                                        "b3BlbnNzaC1rZXktdjEAAAAA",
		"id: " + jwt:                                               "dozjgNryP4J3jVmNHl0w5N",
	}
	for text, secret := range samples {
		out := Redact(text)
		if strings.Contains(out, secret) {
			t.Errorf("Redact(%q) leaked %q -> %q", text, secret, out)
		}
		if !strings.Contains(out, Hidden) {
			t.Errorf("Redact(%q) missing [hidden] -> %q", text, out)
		}
	}
	ordinary := []string{
		"Author: Xiao <x@example.org>",
		`password_hash = ""`,
		"INFO bot: answered in 2.1 s (412 tokens)",
		"ca-certificates/stable-security 20250419+deb13u1 all",
		"Mem: 3796 total, 1412 used",
	}
	for _, text := range ordinary {
		if got := Redact(text); got != text {
			t.Errorf("Redact(%q) = %q, want unchanged", text, got)
		}
	}
}
