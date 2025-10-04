package ldconfig

import (
	"bufio"
	"bytes"
	"cmp"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	ldSoConfPath  = "/etc/ld.so.conf"
	ldSoCachePath = "/etc/ld.so.cache"
	magicVersion  = "ld.so.cache1.1"
)

// glibc on x86-64 has a feature of subsistuting libraries based on their CPU
// capabilities. A shared library placed in x86-64-v4 subdir will be recorded
// in the cache with hwcap 2, and when selecting one library from the several
// with the identical SONAME the dynamic linker wll prefer the library with
// the highest supported hwcap.
//
// Other architectures don't follow this practice, as their capabilities are
// not totally sortable. Instead they use IFUNC feature to do a per-function
// runtime capability check and implementation selection.
var hwcapMappings = map[string]uint64{
	"x86-64-v2": 1 << 0, // Requires SSE4.2, POPCNT, etc.
	"x86-64-v3": 1 << 1, // Requires AVX2, BMI2, etc.
	"x86-64-v4": 1 << 2, // Requires AVX512F, etc.
}

type libInfo struct {
	soname string
	path   string
	hwcap  uint64
}

// MakeCache produces /etc/ld.so.cache in the given rootfs in a glibc-compatible format
func MakeCache(rootDir string) error {
	libDirs, err := parseConf(rootDir, ldSoConfPath)
	if err != nil {
		return err
	}

	var libraries []libInfo
	for _, dir := range libDirs {
		libs, err := findLibs(rootDir, dir)
		if err != nil {
			return err
		}
		libraries = append(libraries, libs...)
	}

	return writeCache(filepath.Join(rootDir, ldSoCachePath), libraries)
}

func parseConf(rootDir string, confPath string) ([]string, error) {
	file, err := os.Open(rootDir + confPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var dirs []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		if globPattern, ok := strings.CutPrefix(line, "include "); ok {
			matches, err := filepath.Glob(rootDir + globPattern)
			if err != nil {
				return nil, err
			}
			for _, match := range matches {
				rel, err := filepath.Rel(rootDir, match)
				if err != nil {
					return nil, err
				}
				subDirs, err := parseConf(rootDir, "/"+rel)
				if err != nil {
					return nil, err
				}
				dirs = append(dirs, subDirs...)
			}
		} else {
			dirs = append(dirs, line)
		}
	}

	return dirs, scanner.Err()
}

func findLibs(rootDir string, dir string) ([]libInfo, error) {
	var libs []libInfo
	if _, err := os.Stat(rootDir + dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	err := filepath.WalkDir(rootDir+dir, func(path string, info fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasPrefix(info.Name(), "lib") || !strings.Contains(info.Name(), ".so.") {
			return nil
		}

		soname, found, err := getSOName(path)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}

		libs = append(libs, libInfo{
			soname: soname,
			path:   path,
			hwcap:  hwcapMappings[filepath.Base(filepath.Dir(path))],
		})
		return nil
	})
	return libs, err
}

func getSOName(path string) (string, bool, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	dyns, err := f.DynString(elf.DT_SONAME)
	if err != nil {
		return "", false, err
	}
	if len(dyns) > 1 {
		return "", false, fmt.Errorf("more than one SONAME found in %s", path)
	}

	if len(dyns) == 0 { // Some .so files don't have a SONAME, so they won't end up in the cache
		return "", false, nil
	}
	return dyns[0], true, nil
}

// cacheEntry defines the binary structure for each library entry in ld.so.cache.
// The layout and size of this struct matches what glibc's ld.so expects.
type cacheEntry struct {
	flags uint32 // Library type flags
	key   uint32 // Offset to SONAME in the string table
	value uint32 // Offset to library path in the string table
	_     uint32 // osVersion field is always 0 on modern systems
	hwcap uint64 // Hardware capabilities (for x86-64, see above)
}

const cacheEntryFlagLibc6 = 1

func writeCache(cachePath string, libs []libInfo) error {
	slices.SortFunc(libs, func(a, b libInfo) int {
		if diff := cmp.Compare(a.soname, b.soname); diff != 0 {
			return diff
		}
		// hwcaps are sorted from the most preferred to the baseline (0)
		return cmp.Compare(b.hwcap, a.hwcap)
	})

	var stringTable bytes.Buffer
	var entries []cacheEntry

	for _, lib := range libs {
		sonameOffset := uint32(stringTable.Len())
		stringTable.WriteString(lib.soname + "\x00")
		pathOffset := uint32(stringTable.Len())
		stringTable.WriteString(lib.path + "\x00")

		entries = append(entries, cacheEntry{
			flags: cacheEntryFlagLibc6, // Current type (since 1997)
			key:   sonameOffset,
			value: pathOffset,
			hwcap: lib.hwcap,
		})
	}

	file, err := os.Create(cachePath)
	if err != nil {
		return err
	}
	defer file.Close()

	hdr := struct {
		magic           [16]byte
		nEntries        uint32
		stringTableSize uint32
		unused          uint32
	}{
		nEntries:        uint32(len(entries)),
		stringTableSize: uint32(stringTable.Len()),
	}
	copy(hdr.magic[:], magicVersion)

	if err := binary.Write(file, binary.LittleEndian, &hdr); err != nil {
		return fmt.Errorf("failed to write cache header: %w", err)
	}

	// entries
	for _, entry := range entries {
		if err := binary.Write(file, binary.LittleEndian, &entry); err != nil {
			return fmt.Errorf("failed to write cache entry: %w", err)
		}
	}

	// string table
	if _, err := file.Write(stringTable.Bytes()); err != nil {
		return fmt.Errorf("failed to write string table: %w", err)
	}

	return file.Close()
}
