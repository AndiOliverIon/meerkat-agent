package inspect

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

const (
	deepest     = 6   // folders further down count for their parent
	mostlyInOne = 0.6 // a folder that is mostly one subfolder is named by that subfolder
)

// Folder is a place that takes up space.
type Folder struct {
	Path   string  `json:"path"`
	SizeGB float64 `json:"sizeGB"`
}

// Folders says where the space went. Complete is false if some folders could
// not be read or the time was over, so the sizes are at least this much.
type Folders struct {
	Biggest  []Folder `json:"biggest"`
	Complete bool     `json:"complete"`
}

// Search says where to look. Closed folders are measured as a whole and nothing
// inside them is named. Skipped folders are not opened at all.
type Search struct {
	Roots, Closed, Skip []string
	Limit               int
	Longest             time.Duration
}

type folder struct {
	size     float64
	children map[string]*folder
}

// Folders measures the disk space folders really use, staying on each root's disk.
func (s Search) Folders() Folders {
	closed, skip := set(s.Closed), set(s.Skip)
	out, end := Folders{Biggest: []Folder{}, Complete: true}, time.Now().Add(s.Longest)
	type link struct{ device, inode uint64 }
	seen := map[link]bool{}
	var measure func(path string, depth int, device uint64, open bool) *folder
	measure = func(path string, depth int, device uint64, open bool) *folder {
		one := &folder{children: map[string]*folder{}}
		entries, err := readFolder(path)
		if err != nil {
			out.Complete = false
		}
		for _, entry := range entries {
			if time.Now().After(end) {
				out.Complete = false
				return one
			}
			place := filepath.Join(path, entry.Name())
			if skip[place] {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue // removed meanwhile
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || uint64(stat.Dev) != device {
				continue
			}
			if !entry.IsDir() {
				if stat.Nlink > 1 {
					file := link{uint64(stat.Dev), uint64(stat.Ino)}
					if seen[file] {
						continue
					}
					seen[file] = true
				}
				one.size += float64(stat.Blocks) * 512
				continue
			}
			child := measure(place, depth+1, device, open && !closed[place])
			one.size += child.size
			if open && depth < deepest {
				one.children[place] = child
			}
		}
		return one
	}
	for _, root := range s.Roots {
		root = filepath.Clean(root)
		var stat syscall.Stat_t
		if syscall.Stat(root, &stat) != nil {
			out.Complete = false
			continue
		}
		top := measure(root, 0, uint64(stat.Dev), !closed[root])
		for path, child := range top.children {
			name, one := narrow(path, child)
			if size := round(one.size / 1e9); size > 0 {
				out.Biggest = append(out.Biggest, Folder{Path: name, SizeGB: size})
			}
		}
	}
	sort.Slice(out.Biggest, func(a, b int) bool {
		if out.Biggest[a].SizeGB != out.Biggest[b].SizeGB {
			return out.Biggest[a].SizeGB > out.Biggest[b].SizeGB
		}
		return out.Biggest[a].Path < out.Biggest[b].Path
	})
	if len(out.Biggest) > s.Limit {
		out.Biggest = out.Biggest[:s.Limit]
	}
	return out
}

// narrow follows the subfolder that holds most of the space.
func narrow(path string, one *folder) (string, *folder) {
	for name, child := range one.children {
		if child.size >= mostlyInOne*one.size {
			return narrow(name, child)
		}
	}
	return path, one
}

func readFolder(path string) ([]fs.DirEntry, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return file.ReadDir(-1)
}

func set(paths []string) map[string]bool {
	out := map[string]bool{}
	for _, path := range paths {
		out[filepath.Clean(path)] = true
	}
	return out
}
