package logins

import (
	"bufio"
	"strings"
)

// section is one [name] block of an INI or simple TOML file, keys in the order written.
type section struct {
	Name string
	Keys map[string]string
}

// parseINI reads AWS's config and credentials files and Modal's TOML: [sections] of
// key = value lines. Quotes around a value are dropped; comments and blank lines skipped.
func parseINI(text string) []section {
	var out []section
	cur := -1
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			name := strings.TrimSpace(line[1 : len(line)-1])
			name = strings.Trim(name, `"'`)
			out = append(out, section{Name: name, Keys: map[string]string{}})
			cur = len(out) - 1
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || cur < 0 {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		out[cur].Keys[strings.TrimSpace(k)] = v
	}
	return out
}

// removeSection drops one [name] block from an INI or TOML file's text, leaving the rest as
// written.
func removeSection(text, name string) (string, bool) {
	var b strings.Builder
	skipping, found := false, false
	for _, line := range strings.SplitAfter(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			n := strings.Trim(strings.TrimSpace(t[1:len(t)-1]), `"'`)
			skipping = n == name
			found = found || skipping
		}
		if !skipping {
			b.WriteString(line)
		}
	}
	return b.String(), found
}

// ghHost is one host in gh's hosts.yml: its accounts and the active one.
type ghHost struct {
	Host   string
	Users  []string
	Active string
}

// parseGHHosts reads gh's hosts.yml. Since gh 2.40 a host lists its accounts under users:
// and names the active one in user:; before that, a host had one user: and no list.
//
//	github.com:
//	    git_protocol: https
//	    users:
//	        teddyoweh:
//	        owehx:
//	    user: owehx
func parseGHHosts(text string) []ghHost {
	var out []ghHost
	var cur *ghHost
	hostIndent, inUsers, usersIndent, childIndent := -1, false, -1, -1
	for _, raw := range strings.Split(text, "\n") {
		if strings.TrimSpace(raw) == "" || strings.HasPrefix(strings.TrimSpace(raw), "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		line := strings.TrimSpace(raw)
		key, val, _ := strings.Cut(line, ":")
		key, val = strings.Trim(strings.TrimSpace(key), `"'`), strings.Trim(strings.TrimSpace(val), `"'`)
		if hostIndent < 0 || indent <= hostIndent {
			out = append(out, ghHost{Host: key})
			cur = &out[len(out)-1]
			hostIndent, inUsers, usersIndent, childIndent = indent, false, -1, -1
			continue
		}
		if inUsers && indent > usersIndent {
			if childIndent < 0 {
				childIndent = indent
			}
			if indent == childIndent {
				cur.Users = append(cur.Users, key)
			}
			continue
		}
		inUsers = false
		switch key {
		case "users":
			inUsers, usersIndent, childIndent = true, indent, -1
		case "user":
			cur.Active = val
		}
	}
	for i := range out {
		if len(out[i].Users) == 0 && out[i].Active != "" {
			out[i].Users = []string{out[i].Active}
		}
	}
	return out
}
