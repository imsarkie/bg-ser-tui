package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

// run executes a command with a timeout and returns its stdout.
func run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%s: %s", name, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return string(out), nil
}

func fetchDocker() ([][]string, error) {
	out, err := run("docker", "ps", "--format", "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}")
	if err != nil {
		return nil, err
	}
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		for len(f) < 5 {
			f = append(f, "")
		}
		rows = append(rows, f[:5])
	}
	return rows, nil
}

// Service sources, from where the unit file lives and whether a package owns it.
const (
	srcPackage  = "package"  // unit file owned by a package from the distro itself
	srcExternal = "external" // third-party package (Docker, MySQL, ...) or a file no package owns
	srcRuntime  = "runtime"  // generated or transient unit with no file on disk
)

// unitFiles maps unit name -> FragmentPath for the given scope.
func unitFiles(scope string, units []string) map[string]string {
	paths := map[string]string{}
	args := append([]string{scopeFlag(scope), "show", "-p", "Id", "-p", "FragmentPath"}, units...)
	out, err := run("systemctl", args...)
	if err != nil {
		return paths
	}
	var id string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "Id="):
			id = strings.TrimPrefix(line, "Id=")
		case strings.HasPrefix(line, "FragmentPath="):
			paths[id] = strings.TrimPrefix(line, "FragmentPath=")
		}
	}
	return paths
}

type owner struct {
	pkg    string
	distro bool // built and shipped by the distribution
}

// distroVendors are substrings of the rpm Vendor tag that mark distro packages.
var distroVendors = []string{"fedora", "red hat", "centos", "rocky", "almalinux", "opensuse", "suse"}

func isDistroVendor(v string) bool {
	v = strings.ToLower(v)
	for _, d := range distroVendors {
		if strings.Contains(v, d) {
			return true
		}
	}
	return false
}

// packageOwners returns file path -> owning package (rpm). The map is nil
// when rpm is unavailable, so callers can fall back to path heuristics.
func packageOwners(paths []string) map[string]owner {
	if _, err := exec.LookPath("rpm"); err != nil || len(paths) == 0 {
		return nil
	}
	out, err := combined(10*time.Second, "rpm", append([]string{"-qf", "--qf", "%{NAME}\t%{VENDOR}\n"}, paths...)...)
	if err != nil {
		return nil
	}
	lines := strings.Split(out, "\n")
	if len(lines) != len(paths) {
		return nil // unexpected output shape; don't guess
	}
	owners := map[string]owner{}
	for i, l := range lines {
		if strings.HasPrefix(l, "file ") || l == "" {
			continue
		}
		name, vendor, _ := strings.Cut(l, "\t")
		owners[paths[i]] = owner{pkg: name, distro: isDistroVendor(vendor)}
	}
	return owners
}

func classify(path string, owners map[string]owner) (source, pkg string) {
	switch {
	case path == "" || strings.HasPrefix(path, "/run/"):
		return srcRuntime, "-"
	case owners != nil:
		if o, ok := owners[path]; ok {
			if o.distro {
				return srcPackage, o.pkg
			}
			return srcExternal, o.pkg // third-party repo package
		}
		return srcExternal, "-"
	case strings.HasPrefix(path, "/usr/lib/") || strings.HasPrefix(path, "/lib/"):
		return srcPackage, "-" // no rpm: assume vendor directories are packages
	}
	return srcExternal, "-"
}

func fetchServices() ([][]string, error) {
	type unit struct{ name, scope, desc string }
	var units []unit
	for _, scope := range []string{"system", "user"} {
		out, err := run("systemctl", scopeFlag(scope), "list-units", "--type=service",
			"--state=running", "--no-legend", "--no-pager", "--plain")
		if err != nil {
			if scope == "system" {
				return nil, err
			}
			continue // user session may be unavailable
		}
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) >= 4 {
				units = append(units, unit{f[0], scope, strings.Join(f[4:], " ")})
			}
		}
	}

	// Resolve each unit's file, then ask the package manager who owns those files.
	files := map[string]map[string]string{}
	for _, scope := range []string{"system", "user"} {
		var names []string
		for _, u := range units {
			if u.scope == scope {
				names = append(names, u.name)
			}
		}
		if len(names) > 0 {
			files[scope] = unitFiles(scope, names)
		}
	}
	seen := map[string]bool{}
	var paths []string
	for _, byUnit := range files {
		for _, p := range byUnit {
			if p != "" && !seen[p] && !strings.HasPrefix(p, "/run/") {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	sort.Strings(paths)
	owners := packageOwners(paths)

	var rows [][]string
	for _, u := range units {
		src, pkg := classify(files[u.scope][u.name], owners)
		rows = append(rows, []string{u.name, u.scope, src, pkg, u.desc})
	}
	// Group order: external first (the interesting ones), then package, then runtime.
	rank := map[string]int{srcExternal: 0, srcPackage: 1, srcRuntime: 2}
	sort.SliceStable(rows, func(i, j int) bool {
		if rank[rows[i][2]] != rank[rows[j][2]] {
			return rank[rows[i][2]] < rank[rows[j][2]]
		}
		return rows[i][0] < rows[j][0]
	})
	return rows, nil
}

var procRe = regexp.MustCompile(`\("([^"]+)",pid=(\d+)`)

func fetchPorts() ([][]string, error) { return fetchPortsWith(false) }

// priv wraps a command in non-interactive sudo when elev is set. `-n` makes it
// fail fast instead of prompting (the TUI authenticates beforehand with `sudo -v`).
func priv(elev bool, name string, args ...string) (string, []string) {
	if elev {
		return "sudo", append([]string{"-n", name}, args...)
	}
	return name, args
}

func isRoot() bool { return os.Geteuid() == 0 }

func fetchPortsWith(elev bool) ([][]string, error) {
	n, a := priv(elev, "ss", "-H", "-ltnup")
	out, err := run(n, a...)
	if err != nil {
		return nil, err
	}
	var rows [][]string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		proc, pid := "-", "-"
		if m := procRe.FindStringSubmatch(line); m != nil {
			proc, pid = m[1], m[2]
		}
		rows = append(rows, []string{f[0], f[4], pid, proc})
	}
	return rows, nil
}

// dockerLogs returns the last lines of a container's combined stdout/stderr.
func dockerLogs(id string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "logs", "--tail", "500", "--timestamps", id).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker logs: %s", strings.TrimSpace(string(out)))
	}
	if len(out) == 0 {
		return "(no log output)", nil
	}
	return string(out), nil
}

type inspectInfo struct {
	Name    string `json:"Name"`
	ID      string `json:"Id"`
	Created string `json:"Created"`
	Path    string `json:"Path"`
	Args    []string
	State   struct {
		Status     string
		Running    bool
		StartedAt  string
		FinishedAt string
		ExitCode   int
		Health     *struct{ Status string }
	}
	RestartCount int
	HostConfig   struct {
		RestartPolicy struct{ Name string }
	}
	Config struct {
		Image  string
		Labels map[string]string
	}
	Mounts []struct {
		Type        string
		Source      string
		Destination string
		RW          bool
	}
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
		Ports    map[string][]struct{ HostIp, HostPort string }
	}
}

// dockerDetails renders a readable summary of `docker inspect`.
// Environment variables are deliberately omitted since they often hold secrets.
func dockerDetails(id string) (string, error) {
	out, err := run("docker", "inspect", id)
	if err != nil {
		return "", err
	}
	var infos []inspectInfo
	if err := json.Unmarshal([]byte(out), &infos); err != nil || len(infos) == 0 {
		return "", fmt.Errorf("docker inspect: cannot parse output")
	}
	i := infos[0]

	var b strings.Builder
	kv := func(k, v string) { fmt.Fprintf(&b, "%-16s %s\n", k+":", v) }
	section := func(s string) { fmt.Fprintf(&b, "\n%s\n", s) }

	kv("Name", strings.TrimPrefix(i.Name, "/"))
	kv("ID", i.ID)
	kv("Image", i.Config.Image)
	kv("Command", strings.TrimSpace(i.Path+" "+strings.Join(i.Args, " ")))
	kv("Created", i.Created)

	section("State")
	kv("Status", i.State.Status)
	if i.State.Health != nil {
		kv("Health", i.State.Health.Status)
	}
	kv("Started", i.State.StartedAt)
	if !i.State.Running {
		kv("Finished", i.State.FinishedAt)
		kv("Exit code", fmt.Sprint(i.State.ExitCode))
	}
	kv("Restarts", fmt.Sprint(i.RestartCount))
	kv("Restart policy", i.HostConfig.RestartPolicy.Name)

	section("Ports")
	var ports []string
	for p, binds := range i.NetworkSettings.Ports {
		if len(binds) == 0 {
			ports = append(ports, p+" (not published)")
		}
		for _, h := range binds {
			ports = append(ports, fmt.Sprintf("%s:%s -> %s", h.HostIp, h.HostPort, p))
		}
	}
	sort.Strings(ports)
	if len(ports) == 0 {
		ports = []string{"none"}
	}
	for _, p := range ports {
		fmt.Fprintf(&b, "  %s\n", p)
	}

	section("Networks")
	var nets []string
	for n, v := range i.NetworkSettings.Networks {
		nets = append(nets, fmt.Sprintf("  %-24s %s", n, v.IPAddress))
	}
	sort.Strings(nets)
	if len(nets) == 0 {
		nets = []string{"  none"}
	}
	b.WriteString(strings.Join(nets, "\n") + "\n")

	section("Mounts")
	if len(i.Mounts) == 0 {
		b.WriteString("  none\n")
	}
	for _, m := range i.Mounts {
		mode := "ro"
		if m.RW {
			mode = "rw"
		}
		fmt.Fprintf(&b, "  [%s %s] %s -> %s\n", m.Type, mode, m.Source, m.Destination)
	}

	if len(i.Config.Labels) > 0 {
		section("Labels")
		keys := make([]string, 0, len(i.Config.Labels))
		for k := range i.Config.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "  %s=%s\n", k, i.Config.Labels[k])
		}
	}
	return b.String(), nil
}

// combined runs a command and returns stdout+stderr even when it exits non-zero
// (systemctl status exits 3 for inactive units, which is still useful output).
func combined(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if len(out) == 0 && err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return strings.TrimRight(string(out), "\n"), nil
}

func scopeFlag(scope string) string {
	if scope == "user" {
		return "--user"
	}
	return "--system"
}

func serviceDetails(unit, scope string) (string, error) {
	return combined(5*time.Second, "systemctl", scopeFlag(scope), "status", unit, "--no-pager", "--full", "--lines=0")
}

// serviceLogs returns journal lines for a unit. limited reports that the
// journal could not be fully read as this user (root/sudo would show more).
func serviceLogs(unit, scope string, elev bool) (out string, limited bool, err error) {
	args := []string{scopeFlag(scope), "-u", unit, "-n", "500", "--no-pager", "-o", "short-iso"}
	// Elevation only applies to the system journal; `sudo journalctl --user` would
	// target root's session, not yours.
	n, a := priv(elev && scope == "system", "journalctl", args...)
	out, err = combined(10*time.Second, n, a...)
	if err != nil {
		return "", false, err
	}
	limited = strings.Contains(out, "insufficient permissions") || strings.Contains(out, "not seeing messages from")
	if out == "" {
		out = "(no log output)"
	}
	return out, limited && scope == "system", nil
}

// portDetails describes the process behind a listening socket. limited reports
// that the owner was hidden from this user (root/sudo would reveal it).
func portDetails(pid, proto, addr string, elev bool) (out string, limited bool, err error) {
	rows, _ := fetchPortsWith(elev)
	if pid == "" || pid == "-" {
		for _, r := range rows { // re-resolve the owner, now possibly with elevated rights
			if r[0] == proto && r[1] == addr && r[2] != "-" {
				pid = r[2]
				break
			}
		}
	}
	if pid == "" || pid == "-" {
		if isRoot() || elev {
			return "No owning process found.\n\nThe socket is held by the kernel or the process just exited.", false, nil
		}
		return "Process details are hidden for this socket.\n\n" +
			"It is owned by another user (often root, e.g. Docker's proxy) or by the kernel.", true, nil
	}

	var b strings.Builder
	n, a := priv(elev, "ps", "-p", pid, "-o", "pid,ppid,user,stat,etime,%cpu,%mem,rss,args", "--cols", "4000")
	ps, err := combined(5*time.Second, n, a...)
	if err != nil {
		return "", false, err
	}
	b.WriteString(ps + "\n\n")
	for _, l := range []string{"exe", "cwd"} {
		path := "/proc/" + pid + "/" + l
		if elev {
			if v, err := run("sudo", "-n", "readlink", path); err == nil {
				fmt.Fprintf(&b, "%-6s %s\n", l+":", strings.TrimSpace(v))
			}
		} else if v, err := os.Readlink(path); err == nil {
			fmt.Fprintf(&b, "%-6s %s\n", l+":", v)
		} else {
			limited = true // other user's process: exe/cwd are unreadable
		}
	}
	b.WriteString("\nListening sockets for this process:\n")
	n2 := 0
	for _, r := range rows {
		if r[2] == pid {
			fmt.Fprintf(&b, "  %-4s %s\n", r[0], r[1])
			n2++
		}
	}
	if n2 == 0 {
		b.WriteString("  none found\n")
	}
	return b.String(), limited && !isRoot(), nil
}
