package policy

import (
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
)

const MaxLength = 4000

type Result struct {
	Kind   string   `json:"kind"` // "read" | "change" | "blocked"
	Labels []string `json:"labels"`
	Reason string   `json:"reason"`
}

func shellTricks(cmd string) bool {
	var quote byte
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if c == '\n' || c == '\r' {
			return true
		}
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
		} else if c == '\\' {
			i++
		} else if c == '$' || c == '`' {
			return true
		} else if c == '\'' || c == '"' {
			if quote == c {
				quote = 0
			} else if quote == 0 {
				quote = c
			}
		}
	}
	return false
}

// shlexSplit matches Python's shlex.shlex(cmd, posix=True, punctuation_chars=True) with whitespace_split=True.
func shlexSplit(cmd string) ([]string, error) {
	const punct = "();<>|&"
	var tokens []string
	var buf strings.Builder
	hasToken := false
	var quote byte
	i := 0
	for i < len(cmd) {
		c := cmd[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			} else {
				buf.WriteByte(c)
			}
			i++
			continue
		}
		if quote == '"' {
			if c == '"' {
				quote = 0
				i++
				continue
			}
			if c == '\\' && i+1 < len(cmd) {
				nxt := cmd[i+1]
				if nxt == '"' || nxt == '\\' || nxt == '$' || nxt == '`' || nxt == '\n' {
					buf.WriteByte(nxt)
					i += 2
					continue
				}
			}
			buf.WriteByte(c)
			i++
			continue
		}
		// Unquoted state
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if hasToken {
				tokens = append(tokens, buf.String())
				buf.Reset()
				hasToken = false
			}
			i++
			continue
		}
		if strings.IndexByte(punct, c) >= 0 {
			if hasToken {
				tokens = append(tokens, buf.String())
				buf.Reset()
				hasToken = false
			}
			j := i
			for j < len(cmd) && strings.IndexByte(punct, cmd[j]) >= 0 {
				j++
			}
			tokens = append(tokens, cmd[i:j])
			i = j
			continue
		}
		if c == '#' && !hasToken {
			break
		}
		if c == '\\' {
			if i+1 >= len(cmd) {
				return nil, errors.New("no escaped character")
			}
			buf.WriteByte(cmd[i+1])
			hasToken = true
			i += 2
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			hasToken = true
			i++
			continue
		}
		buf.WriteByte(c)
		hasToken = true
		i++
	}
	if quote != 0 {
		return nil, errors.New("no closing quotation")
	}
	if hasToken {
		tokens = append(tokens, buf.String())
	}
	return tokens, nil
}

func isAllPunct(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune("();<>|&", rune(s[i])) {
			return false
		}
	}
	return true
}

func splitPiped(cmd string) ([][]string, error) {
	tokens, err := shlexSplit(cmd)
	if err != nil {
		return nil, err
	}
	var parts [][]string
	var words []string
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		nxt := ""
		if i+1 < len(tokens) {
			nxt = tokens[i+1]
		}
		if tok == "|" {
			parts = append(parts, words)
			words = nil
		} else if ((tok == ">" || tok == ">>") && nxt == "/dev/null") || (tok == ">&" && (nxt == "1" || nxt == "2")) {
			if len(words) > 0 && (words[len(words)-1] == "1" || words[len(words)-1] == "2") {
				words = words[:len(words)-1]
			}
			i++
		} else if isAllPunct(tok) {
			return nil, nil
		} else {
			words = append(words, tok)
		}
	}
	parts = append(parts, words)
	for _, p := range parts {
		if len(p) == 0 {
			return nil, nil
		}
	}
	return parts, nil
}

func hasShort(words []string, letters string) bool {
	for _, w := range words {
		if strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") {
			if strings.ContainsAny(w[1:], letters) {
				return true
			}
		}
	}
	return false
}

func hasLong(words []string, names ...string) bool {
	for _, w := range words {
		for _, n := range names {
			if w == n || strings.HasPrefix(w, n+"=") {
				return true
			}
		}
	}
	return false
}

func positional(words []string, takesValue ...string) []string {
	var out []string
	skip := false
	for _, w := range words {
		if skip {
			skip = false
		} else if strings.HasPrefix(w, "-") {
			skip = slices.Contains(takesValue, w)
		} else {
			out = append(out, w)
		}
	}
	return out
}

func subcmd(words []string, takesValue ...string) (string, []string, bool) {
	skip := false
	for i, w := range words {
		if skip {
			skip = false
		} else if strings.HasPrefix(w, "-") {
			skip = slices.Contains(takesValue, w)
		} else {
			return w, words[i+1:], true
		}
	}
	return "", nil, false
}

type ruleFunc func([]string) bool

func ruleAny(_ []string) bool { return true }

func ruleTail(a []string) bool {
	return !hasShort(a, "fF") && !hasLong(a, "--follow")
}

func ruleSort(a []string) bool {
	return !hasShort(a, "o") && !hasLong(a, "--output", "--compress-program")
}

func ruleUniq(a []string) bool {
	return len(positional(a, "-f", "-s", "-w")) <= 1
}

func ruleDate(a []string) bool {
	if hasShort(a, "s") || hasLong(a, "--set") {
		return false
	}
	for _, p := range positional(a, "-d", "-r") {
		if !strings.HasPrefix(p, "+") {
			return false
		}
	}
	return true
}

func ruleHostname(a []string) bool {
	return len(positional(a)) == 0
}

func ruleSS(a []string) bool {
	return !hasShort(a, "K") && !hasLong(a, "--kill")
}

func ruleDmesg(a []string) bool {
	return !hasShort(a, "cCnDE") && !hasLong(a, "--clear", "--read-clear", "--console-level", "--console-off", "--console-on", "--follow", "-w")
}

func ruleTop(a []string) bool {
	return hasShort(a, "b")
}

var findForbidden = map[string]bool{
	"-exec": true, "-execdir": true, "-ok": true, "-okdir": true, "-delete": true,
	"-fprint": true, "-fprint0": true, "-fprintf": true, "-fls": true,
}

func ruleFind(a []string) bool {
	for _, w := range a {
		if findForbidden[w] {
			return false
		}
	}
	return true
}

var reSedPrint = regexp.MustCompile(`^(\d+|\$)(,(\d+|\$))?p$`)

func ruleSed(a []string) bool {
	var scripts []string
	quiet := false
	for i := 0; i < len(a); i++ {
		w := a[i]
		switch w {
		case "-n", "--quiet", "--silent":
			quiet = true
		case "-E", "-r", "--regexp-extended":
		case "-e", "--expression":
			i++
			if i < len(a) {
				scripts = append(scripts, a[i])
			} else {
				scripts = append(scripts, "")
			}
		default:
			if strings.HasPrefix(w, "-") {
				return false
			}
			if len(scripts) == 0 {
				scripts = append(scripts, w)
			}
		}
	}
	if len(scripts) == 0 || !quiet {
		return false
	}
	for _, s := range scripts {
		if !reSedPrint.MatchString(s) {
			return false
		}
	}
	return true
}

func ruleJournalctl(a []string) bool {
	if hasShort(a, "f") || hasLong(a, "--follow", "--rotate", "--flush", "--sync", "--relinquish-var", "--smart-relinquish-var", "--setup-keys", "--update-catalog") {
		return false
	}
	for _, w := range a {
		if strings.HasPrefix(w, "--vacuum") {
			return false
		}
	}
	return true
}

var systemctlRead = map[string]bool{
	"status": true, "show": true, "cat": true, "is-active": true, "is-enabled": true, "is-failed": true,
	"is-system-running": true, "list-units": true, "list-unit-files": true, "list-timers": true,
	"list-sockets": true, "list-dependencies": true, "list-jobs": true, "get-default": true,
}

func ruleSystemctl(a []string) bool {
	sub, _, ok := subcmd(a, "-p", "--property", "-t", "--type", "--state", "-n", "--lines", "-o", "--output", "-H", "--host", "-M", "--machine")
	return !ok || systemctlRead[sub]
}

func ruleDocker(a []string) bool {
	sub, rest, ok := subcmd(a, "-H", "--host", "--context", "-c", "--config", "-l", "--log-level")
	if !ok {
		return false
	}
	switch sub {
	case "ps", "images", "inspect", "version", "info", "top", "port", "history":
		return true
	case "logs":
		return !hasShort(rest, "f") && !hasLong(rest, "--follow")
	case "stats":
		return slices.Contains(rest, "--no-stream")
	case "system":
		pos := positional(rest)
		return len(pos) > 0 && pos[0] == "df"
	case "compose":
		csub, crest, cok := subcmd(rest, "-f", "--file", "-p", "--project-name", "--project-directory", "--env-file", "--profile", "--ansi", "--progress")
		if !cok {
			return false
		}
		switch csub {
		case "ps", "ls", "images", "top", "version":
			return true
		case "logs":
			return !hasShort(crest, "f") && !hasLong(crest, "--follow")
		}
	}
	return false
}

func ruleApt(a []string) bool {
	sub, _, ok := subcmd(a)
	return ok && slices.Contains([]string{"list", "show", "policy", "search"}, sub)
}

func ruleAptCache(a []string) bool {
	sub, _, ok := subcmd(a)
	return ok && slices.Contains([]string{"policy", "show", "search", "depends", "rdepends", "madison", "showpkg", "stats"}, sub)
}

func ruleDpkg(a []string) bool {
	hasFlag := false
	allowed := map[string]bool{"-l": true, "--list": true, "-L": true, "--listfiles": true, "-s": true, "--status": true, "-S": true, "--search": true, "--print-architecture": true}
	for _, w := range a {
		if strings.HasPrefix(w, "-") {
			hasFlag = true
			if !allowed[w] {
				return false
			}
		}
	}
	return hasFlag
}

func ruleVcgencmd(a []string) bool {
	pos := positional(a)
	if len(pos) == 0 {
		return false
	}
	return strings.HasPrefix(pos[0], "get_") || strings.HasPrefix(pos[0], "measure_") || pos[0] == "version" || pos[0] == "commands"
}

func ruleTailscale(a []string) bool {
	sub, rest, ok := subcmd(a, "--socket")
	if !ok {
		return false
	}
	switch sub {
	case "status", "ip", "version", "netcheck", "whois":
		return true
	case "exit-node":
		pos := positional(rest)
		return len(pos) > 0 && pos[0] == "list"
	case "serve", "funnel":
		pos := positional(rest)
		return len(pos) == 1 && pos[0] == "status"
	}
	return false
}

func ruleNmcli(a []string) bool {
	pos := positional(a, "-f", "--fields", "-g", "--get-values", "-m", "--mode", "-c", "--colors", "-e", "--escape", "-w", "--wait")
	if len(pos) == 0 {
		return true
	}
	obj, rest := pos[0], pos[1:]
	if strings.HasPrefix("general", obj) {
		return len(rest) == 0 || (len(rest) == 1 && (rest[0] == "status" || rest[0] == "permissions"))
	}
	if strings.HasPrefix("networking", obj) {
		return len(rest) == 0 || (len(rest) == 1 && rest[0] == "connectivity") || (len(rest) == 2 && rest[0] == "connectivity" && rest[1] == "check")
	}
	if strings.HasPrefix("radio", obj) {
		return len(rest) == 0 || (len(rest) == 1 && slices.Contains([]string{"all", "wifi", "wwan"}, rest[0]))
	}
	if strings.HasPrefix("device", obj) {
		return len(rest) == 0 || rest[0] == "status" || rest[0] == "show" || (len(rest) >= 2 && rest[0] == "wifi" && rest[1] == "list")
	}
	if strings.HasPrefix("connection", obj) {
		return len(rest) == 0 || rest[0] == "show"
	}
	return false
}

var gitRead = map[string]bool{
	"log": true, "status": true, "diff": true, "show": true, "rev-parse": true,
	"describe": true, "ls-files": true, "blame": true, "shortlog": true, "reflog": true,
}

func ruleGit(a []string) bool {
	if hasLong(a, "--output", "--ext-diff", "--exec-path", "--upload-pack", "--textconv") || slices.Contains(a, "-c") {
		return false
	}
	sub, rest, ok := subcmd(a, "-C", "--git-dir", "--work-tree", "-n")
	if !ok {
		return false
	}
	if gitRead[sub] {
		if sub == "reflog" {
			pos := positional(rest)
			if len(pos) > 0 && (pos[0] == "expire" || pos[0] == "delete") {
				return false
			}
		}
		return true
	}
	if sub == "branch" || sub == "tag" {
		return len(positional(rest)) == 0 && !hasShort(rest, "dDmMcC") && !hasLong(rest, "--delete", "--move", "--copy")
	}
	if sub == "remote" {
		pos := positional(rest)
		return len(pos) == 0 || pos[0] == "show"
	}
	return false
}

func ruleTimedatectl(a []string) bool {
	sub, _, ok := subcmd(a)
	return !ok || slices.Contains([]string{"status", "show", "list-timezones", "timesync-status", "show-timesync"}, sub)
}

func ruleHostnamectl(a []string) bool {
	sub, _, ok := subcmd(a)
	return !ok || sub == "status"
}

func ruleCrontab(a []string) bool {
	return len(a) == 1 && a[0] == "-l"
}

func ruleIP(a []string) bool {
	_, rest, _ := subcmd(a)
	if len(rest) == 0 {
		return true
	}
	return slices.Contains([]string{"show", "list", "ls", "get"}, rest[0])
}

var programs = func() map[string]ruleFunc {
	m := map[string]ruleFunc{
		"tail": ruleTail, "sort": ruleSort, "uniq": ruleUniq, "date": ruleDate, "hostname": ruleHostname,
		"ss": ruleSS, "dmesg": ruleDmesg, "top": ruleTop, "find": ruleFind, "journalctl": ruleJournalctl,
		"systemctl": ruleSystemctl, "docker": ruleDocker, "apt": ruleApt, "apt-cache": ruleAptCache,
		"dpkg": ruleDpkg, "dpkg-query": ruleDpkg, "vcgencmd": ruleVcgencmd, "tailscale": ruleTailscale,
		"nmcli": ruleNmcli, "git": ruleGit, "timedatectl": ruleTimedatectl, "hostnamectl": ruleHostnamectl,
		"crontab": ruleCrontab, "sed": ruleSed, "ip": ruleIP,
	}
	for _, p := range []string{
		"cat", "head", "wc", "grep", "egrep", "fgrep", "zgrep", "zcat", "ls", "stat", "df", "du",
		"free", "uptime", "ps", "lsblk", "findmnt", "uname", "cut", "tr", "whoami", "id", "pwd", "echo",
		"file", "which", "readlink", "realpath", "basename", "dirname", "nproc", "lscpu", "lsusb",
		"lsof", "tac", "nl", "diff", "cmp", "md5sum", "sha256sum", "column", "vmstat", "sensors", "who",
		"w", "last", "getent", "groups", "true", "seq", "jq", "rev",
	} {
		m[p] = ruleAny
	}
	return m
}()

// ---- secrets ----

var reSecretFiles = regexp.MustCompile(
	`(^|/)(\.env(\.[\w.-]+)?|[\w.-]+\.env|[\w.-]+\.(key|pem|p12|pfx)|id_[\w-]+|` +
		`\.git-credentials|\.netrc|\.pgpass|\.npmrc|\.pypirc|credentials(\.json)?|secrets?(\.\w+)?|shadow|gshadow)$` +
		`|(^|/)\.ssh(/|$)|^/etc/pi-dash(/|$)|(^|/)\.docker/config\.json$|^/proc/[^/]+/environ$`,
)

func secretWord(w string) bool {
	if strings.HasPrefix(w, "--") {
		if _, after, ok := strings.Cut(w, "="); ok {
			w = after
		}
	}
	w = strings.TrimRight(w, "/")
	return w != "" && reSecretFiles.MatchString(w)
}

func ShowsSecrets(parts [][]string) bool {
	for _, words := range parts {
		for _, w := range words[1:] {
			if secretWord(w) {
				return true
			}
		}
		prog, args := path.Base(words[0]), words[1:]
		if prog == "docker" {
			if s, _, ok := subcmd(args); ok && s == "compose" && slices.Contains(args, "config") {
				return true
			}
		}
		if prog == "nmcli" && (hasShort(args, "s") || hasLong(args, "--show-secrets")) {
			return true
		}
	}
	return false
}

// ---- labels ----

var (
	reSudo     = regexp.MustCompile(`(^|[\s;&|(])sudo\s`)
	reReboot   = regexp.MustCompile(`(?i)\b(reboot|shutdown|halt|poweroff)\b`)
	rePoweroff = regexp.MustCompile(`\b(poweroff|halt)\b|shutdown\s+(-h|-P|--poweroff)`)
	reNetwork  = regexp.MustCompile(`(?i)\b(tailscale|tailscaled|nmcli|networkmanager|networking|wpa_supplicant|wpa_cli|dhcpcd|ufw|iptables|nft|netplan|ifdown|ifup|sshd?|rfkill)\b|\bip\s+(link|addr|address|route)\s+(set|add|del|delete|flush|change|replace)\b`)
	reSysProg  = regexp.MustCompile(`^/(usr/)?s?bin/[\w.+-]+$`)
)

func Labels(cmd string, parts [][]string) []string {
	if parts == nil {
		p, _ := splitPiped(cmd)
		parts = p
	}
	out := []string{}
	if reSudo.MatchString(cmd) {
		out = append(out, "Runs as root")
	}
	if reReboot.MatchString(cmd) {
		if rePoweroff.MatchString(cmd) {
			out = append(out, "Turns the Pi off")
		} else {
			out = append(out, "Restarts the Pi")
		}
	} else if reNetwork.MatchString(cmd) {
		out = append(out, "May cut your connection")
	}
	if len(parts) > 0 && ShowsSecrets(parts) {
		out = append(out, "May show secrets")
	}
	return out
}

// Classify decides whether cmd is read-only ("read"), requires approval ("change"), or refused ("blocked").
func Classify(cmd string) Result {
	if strings.TrimSpace(cmd) == "" {
		return Result{Kind: "blocked", Labels: []string{}, Reason: "the command is empty"}
	}
	if len([]rune(cmd)) > MaxLength || strings.ContainsRune(cmd, 0) {
		return Result{Kind: "blocked", Labels: []string{}, Reason: "commands are limited to 4000 characters"}
	}
	parts, err := splitPiped(cmd)
	change := func(reason string) Result {
		return Result{Kind: "change", Labels: Labels(cmd, parts), Reason: reason}
	}
	if err != nil {
		return change("its quotes don't match up")
	}
	if parts == nil {
		return change("it chains, redirects or backgrounds commands")
	}
	if shellTricks(cmd) {
		return change("it uses $, backticks or line breaks")
	}
	if ShowsSecrets(parts) {
		return change("it may show secrets")
	}
	for _, words := range parts {
		prog := words[0]
		if strings.Contains(prog, "=") {
			return change("it sets environment variables")
		}
		if strings.Contains(prog, "/") && !reSysProg.MatchString(prog) {
			return change(prog + " isn't a system program")
		}
		base := path.Base(prog)
		rule, ok := programs[base]
		if !ok {
			return change(base + " is not on the read-only list")
		}
		if !rule(words[1:]) {
			return change(base + " can change things")
		}
	}
	return Result{Kind: "read", Labels: []string{}, Reason: ""}
}

// ---- redaction ----

const Hidden = "[hidden]"

var (
	rePrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|\z)`)
	reDiscordWH  = regexp.MustCompile(`(https://(?:ptb\.|canary\.)?discord(?:app)?\.com/api/webhooks/\d+/)[\w-]+`)
	reAnthropic  = regexp.MustCompile(`\bsk-ant-[\w-]{8,}`)
	reGitHub     = regexp.MustCompile(`\b(gh[pousr]_|github_pat_)\w{20,}`)
	reTailscale  = regexp.MustCompile(`\btskey-[\w-]{8,}`)
	reAWS        = regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)
	reJWT        = regexp.MustCompile(`\beyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{8,}`)
	reDiscordBot = regexp.MustCompile(`\b[\w-]{23,28}\.[\w-]{6,7}\.[\w-]{27,}`)
	reAuthHeader = regexp.MustCompile(`(?i)(authorization\s*:\s*(?:bearer|basic|token)\s+)\S+`)
	reURLPass    = regexp.MustCompile(`(://[^/\s:@]+:)[^@\s/]+@`)
	reKVSecret   = regexp.MustCompile(`(?i)\b([\w.-]*(?:token|secret|passw(?:or)?d|passwd|api[_-]?key|apikey|access[_-]?key|private[_-]?key|client[_-]?secret|webhook(?:[_-]?url)?|auth[_-]?token|credentials?)[\w.-]*)(["']?\s*[=:]\s*["']?)([^\s"',;]{4,})`)
)

// Redact scrubs private keys, webhooks, API tokens, JWTs, URL passwords, and secret key=value pairs.
func Redact(text string) string {
	text = rePrivateKey.ReplaceAllString(text, "-----BEGIN PRIVATE KEY----- [hidden] -----END PRIVATE KEY-----")
	text = reDiscordWH.ReplaceAllString(text, "${1}"+Hidden)
	text = reAnthropic.ReplaceAllString(text, "sk-ant-"+Hidden)
	text = reGitHub.ReplaceAllString(text, "${1}"+Hidden)
	text = reTailscale.ReplaceAllString(text, "tskey-"+Hidden)
	text = reAWS.ReplaceAllString(text, Hidden)
	text = reJWT.ReplaceAllString(text, Hidden)
	text = reDiscordBot.ReplaceAllString(text, Hidden)
	text = reAuthHeader.ReplaceAllString(text, "${1}"+Hidden)
	text = reURLPass.ReplaceAllString(text, "${1}"+Hidden+"@")
	text = reKVSecret.ReplaceAllStringFunc(text, func(m string) string {
		sub := reKVSecret.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		if strings.HasPrefix(sub[3], Hidden) {
			return m
		}
		return sub[1] + sub[2] + Hidden
	})
	return text
}
