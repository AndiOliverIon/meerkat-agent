//go:build linux

package inspect

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const ticksPerSecond = 100 // USER_HZ, the same on every Linux platform the agent is built for

var serviceOf = regexp.MustCompile(`/system\.slice/(?:.*/)?([^/]+)\.service`)

func readUsage() map[int]usage {
	folders, err := filepath.Glob("/proc/[0-9]*")
	if err != nil || len(folders) == 0 {
		return nil
	}
	out := map[int]usage{}
	for _, folder := range folders {
		pid, err := strconv.Atoi(filepath.Base(folder))
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(folder + "/stat")
		if err != nil {
			continue // it ended meanwhile
		}
		one, ok := parseStat(string(stat))
		if !ok {
			continue
		}
		if memory, err := os.ReadFile(folder + "/statm"); err == nil {
			one.memoryBytes = ownPages(string(memory)) * float64(os.Getpagesize())
		}
		if group, err := os.ReadFile(folder + "/cgroup"); err == nil {
			if service := serviceOf.FindStringSubmatch(string(group)); service != nil {
				one.name = service[1]
			}
		}
		out[pid] = one
	}
	return out
}

// parseStat reads /proc/PID/stat. The name stands in brackets and may itself
// hold spaces and brackets.
func parseStat(text string) (usage, bool) {
	open, end := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
	if open < 0 || end < open {
		return usage{}, false
	}
	fields := strings.Fields(text[end+1:]) // starts at field 3, the state
	if len(fields) < 13 {
		return usage{}, false
	}
	user, err := strconv.ParseFloat(fields[11], 64)
	if err != nil {
		return usage{}, false
	}
	system, err := strconv.ParseFloat(fields[12], 64)
	if err != nil {
		return usage{}, false
	}
	return usage{name: text[open+1 : end], cpuSeconds: (user + system) / ticksPerSecond}, true
}

// ownPages leaves out shared pages, which would count once per process.
func ownPages(text string) float64 {
	fields := strings.Fields(text)
	if len(fields) < 3 {
		return 0
	}
	resident, _ := strconv.ParseFloat(fields[1], 64)
	shared, _ := strconv.ParseFloat(fields[2], 64)
	return max(0, resident-shared)
}

func readFailedServices() []string {
	output, ok := command("systemctl", "list-units", "--state=failed", "--plain", "--no-legend", "--no-pager")
	if !ok {
		return nil
	}
	out := []string{}
	for _, line := range strings.Split(output, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			out = append(out, fields[0])
		}
	}
	return out
}

// readRestartRequired knows Debian's note, and distributions that remove the
// modules of a kernel once a newer one is installed.
func readRestartRequired() *bool {
	required := false
	if _, err := os.Stat("/var/run/reboot-required"); err == nil {
		required = true
	} else if release, err := os.ReadFile("/proc/sys/kernel/osrelease"); err != nil {
		return nil
	} else if _, err := os.Stat("/usr/lib/modules"); err == nil {
		_, err := os.Stat("/usr/lib/modules/" + strings.TrimSpace(string(release)))
		required = os.IsNotExist(err)
	}
	return &required
}

func readDisks() []Disk {
	mounts, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return nil
	}
	out, seen := []Disk{}, map[string]bool{}
	for _, line := range strings.Split(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || !strings.HasPrefix(fields[0], "/dev/") || seen[fields[0]] ||
			strings.HasPrefix(fields[0], "/dev/loop") || strings.HasPrefix(fields[3]+",", "ro,") {
			continue
		}
		path := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(fields[1])
		var stat syscall.Statfs_t
		if syscall.Statfs(path, &stat) != nil {
			continue
		}
		if disk, ok := diskFrom(path, float64(stat.Blocks), float64(stat.Bfree), float64(stat.Bavail), float64(stat.Bsize)); ok {
			seen[fields[0]] = true
			out = append(out, disk)
		}
	}
	return out
}
