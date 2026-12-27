//go:build darwin

// Darwin (macOS) reports the host, processor, memory, disk and load with the
// tools that come with macOS, because its kernel counters need cgo. Resource
// discovery is not implemented and stays null; see discover_darwin.go.

package collect

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndiOliverIon/meerkat-agent/internal/model"
)

const darwinToolTimeout = 8 * time.Second

func readHost() model.Host {
	name, _ := os.Hostname()
	kernel, _ := syscall.Sysctl("kern.osrelease")
	host := model.Host{
		Name:     name,
		OS:       "macOS",
		Kernel:   kernel,
		Arch:     runtime.GOARCH,
		Platform: "darwin",
	}
	if version, ok := darwinTool("/usr/bin/sw_vers", "-productVersion"); ok {
		host.OS = "macOS " + strings.TrimSpace(version)
	}
	if boot, ok := darwinTool("/usr/sbin/sysctl", "-n", "kern.boottime"); ok {
		if started, ok := parseDarwinBootTime(boot); ok {
			if seconds := time.Now().Unix() - started; seconds >= 0 {
				up := uint64(seconds)
				host.UptimeSeconds = &up
			}
		}
	}
	return host
}

// readMem counts what programs and the system hold, like Activity Monitor's
// "Memory Used": files kept only for speed are free for the taking.
func readMem() (usedGB, totalGB float64, ok bool) {
	size, ok := darwinTool("/usr/sbin/sysctl", "-n", "hw.memsize")
	if !ok {
		return 0, 0, false
	}
	total, err := strconv.ParseFloat(strings.TrimSpace(size), 64)
	if err != nil || total <= 0 {
		return 0, 0, false
	}
	pages, ok := darwinTool("/usr/bin/vm_stat")
	if !ok {
		return 0, 0, false
	}
	used, ok := parseDarwinMemory(pages)
	if !ok {
		return 0, 0, false
	}
	return used / (1 << 30), total / (1 << 30), true
}

func readDisk(path string) (usedGB, totalGB, percent float64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, 0, false
	}
	usedGB, totalGB, percent = diskUsageFromStatfs(
		float64(st.Blocks),
		float64(st.Bfree),
		float64(st.Bavail),
		float64(st.Bsize),
	)
	return usedGB, totalGB, percent, true
}

// readCPUSample has no cumulative counters to offer; measureCPU does the work.
func readCPUSample() (busy, total uint64, ok bool) { return 0, 0, false }

// measureCPU lets top watch for one second. Its first reading is an average
// since the start of the machine, so only the second one counts.
func measureCPU() (percent float64, ok bool) {
	output, ok := darwinTool("/usr/bin/top", "-l", "2", "-n", "0", "-s", "1")
	if !ok {
		return 0, false
	}
	return parseDarwinCPU(output)
}

func readLoad() (one, five, fifteen float64, ok bool) {
	output, ok := darwinTool("/usr/sbin/sysctl", "-n", "vm.loadavg")
	if !ok {
		return 0, 0, 0, false
	}
	return parseDarwinLoad(output)
}

func darwinTool(name string, arguments ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), darwinToolTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, name, arguments...)
	command.Env = append(os.Environ(), "LC_ALL=C")
	output, err := command.Output()
	return string(output), err == nil
}

var (
	darwinBootTime = regexp.MustCompile(`sec = (\d+)`)
	darwinPageSize = regexp.MustCompile(`page size of (\d+) bytes`)
	darwinPages    = regexp.MustCompile(`(?m)^"?([^":\n]+)"?:\s+(\d+)\.`)
	darwinIdle     = regexp.MustCompile(`CPU usage:.*?([\d.]+)% idle`)
)

func parseDarwinBootTime(text string) (int64, bool) {
	found := darwinBootTime.FindStringSubmatch(text)
	if found == nil {
		return 0, false
	}
	seconds, err := strconv.ParseInt(found[1], 10, 64)
	return seconds, err == nil
}

func parseDarwinMemory(text string) (usedBytes float64, ok bool) {
	size := darwinPageSize.FindStringSubmatch(text)
	if size == nil {
		return 0, false
	}
	pageSize, _ := strconv.ParseFloat(size[1], 64)
	pages := map[string]float64{}
	for _, row := range darwinPages.FindAllStringSubmatch(text, -1) {
		pages[row[1]], _ = strconv.ParseFloat(row[2], 64)
	}
	for _, needed := range []string{"Anonymous pages", "Pages purgeable", "Pages wired down", "Pages occupied by compressor"} {
		if _, ok := pages[needed]; !ok {
			return 0, false
		}
	}
	return pageSize * (pages["Anonymous pages"] - pages["Pages purgeable"] + pages["Pages wired down"] +
		pages["Pages occupied by compressor"]), true
}

func parseDarwinCPU(text string) (percent float64, ok bool) {
	readings := darwinIdle.FindAllStringSubmatch(text, -1)
	if len(readings) < 2 {
		return 0, false
	}
	idle, err := strconv.ParseFloat(readings[len(readings)-1][1], 64)
	if err != nil || idle < 0 || idle > 100 {
		return 0, false
	}
	return 100 - idle, true
}

func parseDarwinLoad(text string) (one, five, fifteen float64, ok bool) {
	fields := strings.Fields(strings.Trim(strings.TrimSpace(text), "{}"))
	if len(fields) != 3 {
		return 0, 0, 0, false
	}
	var values [3]float64
	for i, field := range fields {
		value, err := strconv.ParseFloat(field, 64)
		if err != nil {
			return 0, 0, 0, false
		}
		values[i] = value
	}
	return values[0], values[1], values[2], true
}
