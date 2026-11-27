package dwarf

import (
	"bytes"
	"compress/zlib"
	"debug/dwarf"
	"debug/elf"
	"debug/gosym"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
)

// minimalDWARFNames lists the DWARF sections required to read CompileUnits,
// Subprograms, FormalParameters, and PC ranges (for SeekPC). Heavy sections
// such as .debug_line, .debug_frame, .debug_loc, and .debug_loclists are
// intentionally skipped to cut startup decompression time and memory usage.
var (
	baseSectionNames = [4]string{"abbrev", "info", "ranges", "str"}
	// DWARF 5 auxiliary sections added via (*dwarf.Data).AddSection when present.
	extraSectionNames = [4]string{"addr", "str_offsets", "line_str", "rnglists"}
)

// openMinimalDWARF loads only the DWARF sections needed for function parameter
// discovery. If minimal loading fails (for example due to an unusual binary
// layout or future DWARF format), it falls back to the stdlib full DWARF()
// loader so reliability is never sacrificed.
func openMinimalDWARF(path string) (*dwarf.Data, error) {
	switch runtime.GOOS {
	case "darwin":
		return openMachODWARF(path)
	case "linux", "android", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos":
		return openELFDWARF(path)
	case "windows":
		return openPEDWARF(path)
	default:
		return nil, fmt.Errorf("not support %s", runtime.GOOS)
	}
}

func buildMinimalDWARF(secData map[string][]byte) (*dwarf.Data, error) {
	if len(secData["info"]) == 0 || len(secData["abbrev"]) == 0 {
		return nil, errors.New("missing required DWARF sections (.debug_info / .debug_abbrev)")
	}
	d, err := dwarf.New(
		secData["abbrev"],
		nil, // aranges (unused)
		nil, // frame (unused)
		secData["info"],
		nil, // line (unused)
		nil, // pubnames (unused)
		secData["ranges"],
		secData["str"],
	)
	if err != nil {
		return nil, err
	}
	for _, name := range extraSectionNames {
		if b := secData[name]; len(b) > 0 {
			if err := d.AddSection(".debug_"+name, b); err != nil {
				return nil, err
			}
		}
	}
	return d, nil
}

// decompressZLIBSection handles GNU-style "ZLIB" compressed DWARF sections
// (__zdebug_* on Mach-O, legacy .zdebug_* on ELF/PE).
func decompressZLIBSection(b []byte) ([]byte, error) {
	if len(b) < 12 || string(b[:4]) != "ZLIB" {
		return b, nil
	}
	dlen := binary.BigEndian.Uint64(b[4:12])
	r, err := zlib.NewReader(bytes.NewReader(b[12:]))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := make([]byte, dlen)
	if _, err := io.ReadFull(r, out); err != nil {
		return nil, err
	}
	return out, nil
}

func wantSectionKey(name string) (key string, ok bool) {
	for _, n := range baseSectionNames {
		if name == n {
			return n, true
		}
	}
	for _, n := range extraSectionNames {
		if name == n {
			return n, true
		}
	}
	return "", false
}

func openMachODWARF(path string) (*dwarf.Data, error) {
	f, closer, err := openMachOFile(path)
	if err != nil {
		return nil, err
	}
	defer closer.Close()

	secData := make(map[string][]byte, 8)
	for _, s := range f.Sections {
		if s.Seg != "__DWARF" {
			continue
		}
		var suffix string
		switch {
		case strings.HasPrefix(s.Name, "__debug_"):
			suffix = s.Name[len("__debug_"):]
		case strings.HasPrefix(s.Name, "__zdebug_"):
			suffix = s.Name[len("__zdebug_"):]
		default:
			continue
		}
		// Mach-O section names are truncated to 16 bytes (e.g. "__zdebug_str_off",
		// "__debug_str_offs", "__zdebug_rnglist", "__zdebug_line_st").
		key, ok := matchMachOSectionKey(suffix)
		if !ok {
			continue
		}
		raw, err := s.Data()
		if err != nil {
			return f.DWARF()
		}
		if strings.HasPrefix(s.Name, "__zdebug_") {
			raw, err = decompressZLIBSection(raw)
			if err != nil {
				return f.DWARF()
			}
		}
		secData[key] = raw
	}
	d, err := buildMinimalDWARF(secData)
	if err != nil {
		return f.DWARF()
	}
	return d, nil
}

func matchMachOSectionKey(suffix string) (string, bool) {
	if key, ok := wantSectionKey(suffix); ok {
		return key, true
	}
	for _, n := range extraSectionNames {
		if len(suffix) >= 6 && strings.HasPrefix(n, suffix) {
			return n, true
		}
	}
	return "", false
}

func openMachOFile(path string) (*macho.File, io.Closer, error) {
	f, err := macho.Open(path)
	if err == nil {
		return f, f, nil
	}
	fat, fatErr := macho.OpenFat(path)
	if fatErr != nil {
		return nil, nil, err
	}
	wantCPU := macho.CpuAmd64
	if runtime.GOARCH == "arm64" {
		wantCPU = macho.CpuArm64
	}
	for _, arch := range fat.Arches {
		if arch.Cpu == wantCPU {
			return arch.File, fat, nil
		}
	}
	fat.Close()
	return nil, nil, err
}

func openELFDWARF(path string) (*dwarf.Data, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	secData := make(map[string][]byte, 8)
	for _, s := range f.Sections {
		var suffix string
		var legacyZ bool
		switch {
		case strings.HasPrefix(s.Name, ".debug_"):
			suffix = s.Name[len(".debug_"):]
		case strings.HasPrefix(s.Name, ".zdebug_"):
			suffix = s.Name[len(".zdebug_"):]
			legacyZ = true
		default:
			continue
		}
		key, ok := wantSectionKey(suffix)
		if !ok {
			continue
		}
		raw, err := s.Data()
		if err != nil {
			return f.DWARF()
		}
		if legacyZ {
			raw, err = decompressZLIBSection(raw)
			if err != nil {
				return f.DWARF()
			}
		}
		secData[key] = raw
	}
	d, err := buildMinimalDWARF(secData)
	if err != nil {
		return f.DWARF()
	}
	return d, nil
}

func openPEDWARF(path string) (*dwarf.Data, error) {
	f, err := pe.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	secData := make(map[string][]byte, 8)
	for _, s := range f.Sections {
		var suffix string
		var legacyZ bool
		switch {
		case strings.HasPrefix(s.Name, ".debug_"):
			suffix = s.Name[len(".debug_"):]
		case strings.HasPrefix(s.Name, ".zdebug_"):
			suffix = s.Name[len(".zdebug_"):]
			legacyZ = true
		default:
			continue
		}
		key, ok := wantSectionKey(suffix)
		if !ok {
			continue
		}
		raw, err := s.Data()
		if err != nil {
			return f.DWARF()
		}
		if s.VirtualSize > 0 && s.VirtualSize < s.Size && uint32(len(raw)) > s.VirtualSize {
			raw = raw[:s.VirtualSize]
		}
		if legacyZ {
			raw, err = decompressZLIBSection(raw)
			if err != nil {
				return f.DWARF()
			}
		}
		secData[key] = raw
	}
	d, err := buildMinimalDWARF(secData)
	if err != nil {
		return f.DWARF()
	}
	return d, nil
}

// pclntabCache caches parsed Go symbol tables per executable path so AST
// fallback for autogenerated method-value wrappers (*T).M-fm only parses
// .gopclntab / __gopclntab once per process.
var pclntabCache sync.Map // string -> *gosym.Table (nil = unavailable)

func lookupPclntabFunc(exePath, symName string) (file string, line int, ok bool) {
	if exePath == "" || symName == "" {
		return "", 0, false
	}
	tab := loadPclntab(exePath)
	if tab == nil {
		return "", 0, false
	}
	fn := tab.LookupFunc(symName)
	if fn == nil {
		return "", 0, false
	}
	file, line, _ = tab.PCToLine(fn.Entry)
	if file == "" || line <= 0 {
		return "", 0, false
	}
	return file, line, true
}

func loadPclntab(path string) *gosym.Table {
	if v, ok := pclntabCache.Load(path); ok {
		tab, _ := v.(*gosym.Table)
		return tab
	}
	tab := parsePclntab(path)
	if tab != nil {
		pclntabCache.Store(path, tab)
	} else {
		pclntabCache.Store(path, nil)
	}
	return tab
}

func parsePclntab(path string) *gosym.Table {
	var pclntab []byte
	var textStart uint64

	switch runtime.GOOS {
	case "darwin":
		f, err := macho.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		sec := f.Section("__gopclntab")
		if sec == nil {
			return nil
		}
		pclntab, err = sec.Data()
		if err != nil {
			return nil
		}
		if text := f.Section("__text"); text != nil {
			textStart = text.Addr
		}
	case "linux", "android", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos":
		f, err := elf.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		sec := f.Section(".gopclntab")
		if sec == nil {
			return nil
		}
		pclntab, err = sec.Data()
		if err != nil {
			return nil
		}
		if text := f.Section(".text"); text != nil {
			textStart = text.Addr
		}
	default:
		return nil
	}

	lt := gosym.NewLineTable(pclntab, textStart)
	tab, err := gosym.NewTable(nil, lt)
	if err != nil {
		return nil
	}
	return tab
}
