// Package inspect takes a closer look at the host for its owner: what uses the
// processor and memory, which services failed, every disk, and the biggest
// folders. It only reads.
//
// It is kept apart from the snapshot in package collect on purpose. A snapshot
// is served and relayed to the Meerkat app; what a host runs stays with whoever
// calls the command on that host.
//
// Like in the snapshot, null means "not obtained", never "none".
package inspect

import (
	"context"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sampleTime     = time.Second
	commandTimeout = 8 * time.Second
	listed         = 5
)

// Details is the closer look.
type Details struct {
	ByCPU           []Process `json:"byCPU"`
	ByMemory        []Process `json:"byMemory"`
	FailedServices  []string  `json:"failedServices"`
	RestartRequired *bool     `json:"restartRequired"`
	Disks           []Disk    `json:"disks"`
	GPU             *GPU      `json:"gpu"`
}

// Process is a program or service: all its processes together.
type Process struct {
	Name       string  `json:"name"`
	CPUPercent float64 `json:"cpuPercent"` // of the whole machine
	MemoryGB   float64 `json:"memoryGB"`
}

// Disk is one mounted, writable, local file system.
type Disk struct {
	Path    string  `json:"path"`
	UsedGB  float64 `json:"usedGB"`
	TotalGB float64 `json:"totalGB"`
	Percent float64 `json:"percent"`
}

// GPU is an NVIDIA graphics card.
type GPU struct {
	Name          string  `json:"name"`
	Percent       float64 `json:"percent"`
	MemoryUsedGB  float64 `json:"memoryUsedGB"`
	MemoryTotalGB float64 `json:"memoryTotalGB"`
	Celsius       float64 `json:"celsius"`
}

// usage is what one process used so far.
type usage struct {
	name        string
	cpuSeconds  float64
	memoryBytes float64
}

// Look measures for about a second.
func Look() Details {
	byCPU, byMemory := busiest()
	return Details{
		ByCPU:           byCPU,
		ByMemory:        byMemory,
		FailedServices:  readFailedServices(),
		RestartRequired: readRestartRequired(),
		Disks:           readDisks(),
		GPU:             readGPU(),
	}
}

func busiest() (byCPU, byMemory []Process) {
	before, started := readUsage(), time.Now()
	if before == nil {
		return nil, nil
	}
	time.Sleep(sampleTime)
	after := readUsage()
	if after == nil {
		return nil, nil
	}
	all := compare(before, after, time.Since(started).Seconds()*float64(runtime.NumCPU()))
	return top(all, func(p Process) float64 { return p.CPUPercent }),
		top(all, func(p Process) float64 { return p.MemoryGB })
}

// compare adds up the processes of each program. available is the processor
// time, in seconds, that the machine had between the two readings.
func compare(before, after map[int]usage, available float64) []Process {
	type sum struct{ cpu, memory float64 }
	sums := map[string]*sum{}
	for pid, now := range after {
		if pid == os.Getpid() {
			continue // looking is not what the machine is busy with
		}
		one := sums[now.name]
		if one == nil {
			one = &sum{}
			sums[now.name] = one
		}
		one.memory += now.memoryBytes
		// A process that started in between is left out: its first reading may
		// belong to another program that had the same number.
		if earlier, ok := before[pid]; ok && earlier.name == now.name && now.cpuSeconds > earlier.cpuSeconds {
			one.cpu += now.cpuSeconds - earlier.cpuSeconds
		}
	}
	out := make([]Process, 0, len(sums))
	for name, one := range sums {
		process := Process{Name: name, MemoryGB: round(one.memory / (1 << 30))}
		if available > 0 {
			process.CPUPercent = round(math.Min(100, 100*one.cpu/available))
		}
		out = append(out, process)
	}
	return out
}

func top(all []Process, value func(Process) float64) []Process {
	out := []Process{}
	for _, one := range all {
		if value(one) > 0 {
			out = append(out, one)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if value(out[a]) != value(out[b]) {
			return value(out[a]) > value(out[b])
		}
		return out[a].Name < out[b].Name
	})
	if len(out) > listed {
		out = out[:listed]
	}
	return out
}

func readGPU() *GPU {
	output, ok := command("nvidia-smi", "--query-gpu=name,utilization.gpu,memory.used,memory.total,temperature.gpu",
		"--format=csv,noheader,nounits")
	if !ok {
		return nil
	}
	return parseGPU(output)
}

// parseGPU reads the first card.
func parseGPU(output string) *GPU {
	fields := strings.Split(strings.SplitN(output, "\n", 2)[0], ",")
	if len(fields) != 5 {
		return nil
	}
	var numbers [4]float64
	for i, field := range fields[1:] {
		value, err := strconv.ParseFloat(strings.TrimSpace(field), 64)
		if err != nil {
			return nil
		}
		numbers[i] = value
	}
	return &GPU{Name: strings.TrimSpace(fields[0]), Percent: numbers[0],
		MemoryUsedGB: round(numbers[1] / 1024), MemoryTotalGB: round(numbers[2] / 1024), Celsius: numbers[3]}
}

func command(name string, arguments ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, name, arguments...).Output()
	return string(output), err == nil
}

// diskFrom counts like df: space only the system may use is not available.
func diskFrom(path string, blocks, free, available, blockSize float64) (Disk, bool) {
	used := (blocks - free) * blockSize
	if blocks <= 0 || used+available*blockSize <= 0 {
		return Disk{}, false
	}
	return Disk{Path: path, UsedGB: round(used / 1e9), TotalGB: round(blocks * blockSize / 1e9),
		Percent: round(100 * used / (used + available*blockSize))}, true
}

func round(value float64) float64 { return math.Round(value*10) / 10 }
