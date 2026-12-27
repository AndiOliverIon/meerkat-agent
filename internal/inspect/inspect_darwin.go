//go:build darwin

package inspect

import (
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const (
	mountReadOnly = 0x1
	mountLocal    = 0x1000
)

var (
	appOf       = regexp.MustCompile(`/([^/]+)\.app/`)
	containerOf = regexp.MustCompile(`^/dev/disk\d+`)
)

func readUsage() map[int]usage {
	output, ok := command("/bin/ps", "-Axo", "pid=,time=,rss=,comm=")
	if !ok {
		return nil
	}
	return parsePS(output)
}

func parsePS(output string) map[int]usage {
	out := map[int]usage{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		seconds, ok := parseTime(fields[1])
		kilobytes, err2 := strconv.ParseFloat(fields[2], 64)
		if err != nil || !ok || err2 != nil {
			continue
		}
		program := strings.Join(fields[3:], " ")
		name := path.Base(program)
		if app := appOf.FindStringSubmatch(program); app != nil { // the outermost app, not its helpers
			name = app[1]
		}
		out[pid] = usage{name: name, cpuSeconds: seconds, memoryBytes: kilobytes * 1024}
	}
	return out
}

// parseTime reads ps times such as 12:03.45 or 1:12:03.45.
func parseTime(text string) (float64, bool) {
	total := 0.0
	for _, part := range strings.Split(text, ":") {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, false
		}
		total = total*60 + value
	}
	return total, true
}

// launchd keeps no list of failed services that means anything to an owner.
func readFailedServices() []string { return nil }

func readRestartRequired() *bool { return nil }

func readDisks() []Disk {
	out, seen := []Disk{}, map[string]bool{}
	add := func(name, place string, needed bool) {
		var stat syscall.Statfs_t
		if syscall.Statfs(place, &stat) != nil {
			return
		}
		if !needed && (stat.Flags&mountReadOnly != 0 || stat.Flags&mountLocal == 0 || text(stat.Mntonname[:]) != place) {
			return
		}
		if disk, ok := diskFrom(name, float64(stat.Blocks), float64(stat.Bfree), float64(stat.Bavail), float64(stat.Bsize)); ok {
			// Volumes of one APFS container share its space, so each container counts once.
			container := containerOf.FindString(text(stat.Mntfromname[:]))
			if container != "" && seen[container] {
				return
			}
			seen[container] = true
			out = append(out, disk)
		}
	}
	add("/", "/System/Volumes/Data", true)
	entries, _ := os.ReadDir("/Volumes")
	for _, entry := range entries {
		if entry.IsDir() {
			add("/Volumes/"+entry.Name(), "/Volumes/"+entry.Name(), false)
		}
	}
	return out
}

func text(characters []int8) string {
	out := []byte{}
	for _, one := range characters {
		if one == 0 {
			break
		}
		out = append(out, byte(one))
	}
	return string(out)
}
