package main

import (
	"bytes"
	"debug/elf"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// wrapper runs the tool as one of the programs FFmpeg's configure and
// Makefile, and those of what it links, call for a Zig target: cc, c++, ar,
// ranlib, nm, readelf or pkg-config.
func wrapper(mode string, args []string) int {
	switch mode {
	case "cc", "c++":
		return execZig(append([]string{mode, "-target", os.Getenv("NSGO_MEDIA_ZIG_TARGET")}, ccArgs(os.Getenv("NSGO_MEDIA_ZIG_TARGET"), args)...))
	case "ar", "ranlib":
		return execZig(append([]string{mode}, args...))
	case "pkg-config":
		return pkgConfig(os.Getenv("NSGO_MEDIA_PKG_ROOT"), args)
	case "readelf":
		return readelf(args)
	case "nm":
		return nm(os.Stdout, args)
	}
	fmt.Fprintln(os.Stderr, "unknown wrapper", mode)
	return 2
}

func execZig(args []string) int {
	zig := os.Getenv("NSGO_MEDIA_ZIG")
	err := syscall.Exec(zig, append([]string{zig}, args...), os.Environ())
	fmt.Fprintln(os.Stderr, "exec zig:", err)
	return 1
}

// ccArgs adapts the flags configure passes for MinGW and GNU ld to Zig's
// linker, and makes shared libraries find their siblings and drop symbols.
func ccArgs(triple string, args []string) []string {
	var out []string
	shared := false
	for _, a := range args {
		switch {
		case a == "-Wl,--pic-executable,-e,mainCRTStartup":
			out = append(out, "-Wl,-e,mainCRTStartup")
		case strings.HasPrefix(a, "-Wl,--image-base,"):
		case a == "-march=armv8-a" && strings.HasPrefix(triple, "aarch64"):
			// AArch64's baseline, which OpenH264 asks for and Zig takes for an unknown CPU.
		case strings.HasPrefix(a, "-march=armv") && strings.HasPrefix(triple, "aarch64"):
			out = append(out, zigMarch(a))
		default:
			if a == "-shared" {
				shared = true
			}
			out = append(out, a)
		}
	}
	if strings.Contains(triple, "linux") {
		// libva's own libraries need symbols from a newer glibc than the
		// target's; they are the system's at run time.
		out = append(out, "-Wl,--allow-shlib-undefined")
		if shared {
			out = append(out, "-Wl,-rpath,$ORIGIN")
		}
	}
	if shared {
		out = append(out, "-s")
	}
	return out
}

// zigMarch turns Clang's -march of an AArch64 architecture and its
// extensions, which libaom compiles its variants for, into the -mcpu Zig
// takes instead: -march=armv8.2-a+dotprod is -mcpu=generic+v8_2a+dotprod.
func zigMarch(flag string) string {
	arch, exts, _ := strings.Cut(strings.TrimPrefix(flag, "-march=armv"), "+")
	cpu := "-mcpu=generic+v" + strings.ReplaceAll(strings.TrimSuffix(arch, "-a"), ".", "_") + "a"
	if exts != "" {
		cpu += "+" + exts
	}
	return cpu
}

// pkgConfig answers configure's pkg-config questions from the unpacked
// libva packages under root and the libxml2 the builder made, and for
// nothing else, so no library of the build host is found.
func pkgConfig(root string, args []string) int {
	var mode string
	var pkgs []string
	// configure passes a package and its version as one argument.
	var split []string
	for _, a := range args {
		split = append(split, strings.Fields(a)...)
	}
	args = split
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--version":
			fmt.Println("0.29.2")
			return 0
		case a == "--exists", a == "--cflags", a == "--libs", a == "--modversion":
			mode = a
		case strings.HasPrefix(a, "--"):
		case a == ">=" || a == "<=" || a == "=" || a == ">" || a == "<":
			i++ // skip the version that follows
		default:
			pkgs = append(pkgs, a)
		}
	}
	// Debian's multiarch directory is the Zig target's CPU: x86_64 or aarch64.
	cpu, _, _ := strings.Cut(os.Getenv("NSGO_MEDIA_ZIG_TARGET"), "-")
	lib := filepath.Join(root, "usr", "lib", cpu+"-linux-gnu")
	var flags []string
	version := "1.17.0"
	for _, p := range pkgs {
		switch p {
		case "libxml-2.0":
			cflags, libs := os.Getenv("NSGO_MEDIA_LIBXML2_CFLAGS"), os.Getenv("NSGO_MEDIA_LIBXML2_LIBS")
			if libs == "" {
				return 1
			}
			flags = append(flags, strings.Fields(cflags+" "+libs)...)
			version = "2.15.4"
			continue
		case "ffnvcodec":
			cflags := os.Getenv("NSGO_MEDIA_FFNVCODEC_CFLAGS")
			if cflags == "" {
				return 1
			}
			flags = append(flags, strings.Fields(cflags)...)
			version = "12.1.14.1"
			continue
		case "vpl":
			cflags, libs := os.Getenv("NSGO_MEDIA_VPL_CFLAGS"), os.Getenv("NSGO_MEDIA_VPL_LIBS")
			if libs == "" {
				return 1
			}
			flags = append(flags, strings.Fields(cflags+" "+libs)...)
			version = "2.17.0"
			continue
		case "opus", "vpx", "dav1d", "aom":
			name := strings.ToUpper(p)
			cflags, libs := os.Getenv("NSGO_MEDIA_"+name+"_CFLAGS"), os.Getenv("NSGO_MEDIA_"+name+"_LIBS")
			if libs == "" {
				return 1
			}
			flags = append(flags, strings.Fields(cflags+" "+libs)...)
			version = map[string]string{"opus": "1.5.2", "vpx": "1.17.0", "dav1d": "1.5.5", "aom": "3.15.3"}[p]
			continue
		case "openh264":
			cflags, libs := os.Getenv("NSGO_MEDIA_OPENH264_CFLAGS"), os.Getenv("NSGO_MEDIA_OPENH264_LIBS")
			if libs == "" {
				return 1
			}
			flags = append(flags, strings.Fields(cflags+" "+libs)...)
			version = "2.7.0"
			continue
		}
		if root == "" {
			return 1
		}
		switch p {
		case "libva":
			flags = append(flags, "-I"+filepath.Join(root, "usr", "include"), "-L"+lib, "-lva")
		case "libva-drm":
			flags = append(flags, "-I"+filepath.Join(root, "usr", "include"), "-L"+lib, "-lva-drm", "-lva")
		default:
			return 1
		}
	}
	switch mode {
	case "--cflags":
		fmt.Println(strings.Join(filter(flags, "-I", "-D"), " "))
	case "--libs":
		fmt.Println(strings.Join(filter(flags, "-L", "-l"), " "))
	case "--modversion":
		fmt.Println(version)
	}
	return 0
}

// readelf answers libvpx's configure, which runs readelf -WS on an ELF
// object nasm assembled to check its sections' alignment: a line per
// section ending in its alignment.
func readelf(args []string) int {
	if len(args) == 0 {
		return 2
	}
	f, err := elf.Open(args[len(args)-1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "readelf:", err)
		return 1
	}
	defer f.Close()
	for i, s := range f.Sections {
		fmt.Printf("  [%2d] %s %s %d\n", i, s.Name, s.Type, s.Addralign)
	}
	return 0
}

func filter(flags []string, prefixes ...string) []string {
	var out []string
	for _, f := range flags {
		for _, p := range prefixes {
			if strings.HasPrefix(f, p) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// nm prints the global symbols the objects and archives in args define, as
// nm --defined-only -g does, for ELF and COFF. FFmpeg makes the export list
// of a Windows library from it, and GNU nm cannot read AArch64's COFF.
func nm(w io.Writer, args []string) int {
	for _, path := range args {
		if strings.HasPrefix(path, "-") {
			continue
		}
		data, err := os.ReadFile(path)
		if err == nil {
			err = printSymbols(w, data)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "nm: %s: %v\n", path, err)
			return 1
		}
	}
	return 0
}

// printSymbols prints the global symbols data, an object or an archive of
// them, defines.
func printSymbols(w io.Writer, data []byte) error {
	const magic, header = "!<arch>\n", 60
	if !bytes.HasPrefix(data, []byte(magic)) {
		names, err := definedSymbols(data)
		for _, name := range names {
			fmt.Fprintf(w, "%016x T %s\n", 0, name)
		}
		return err
	}
	for rest := data[len(magic):]; len(rest) > 0; {
		if len(rest) < header {
			return io.ErrUnexpectedEOF
		}
		name := strings.TrimSpace(string(rest[:16]))
		size, err := strconv.Atoi(strings.TrimSpace(string(rest[48:58])))
		if err != nil || size < 0 || header+size > len(rest) {
			return fmt.Errorf("member %q has no valid size", name)
		}
		// The members / and // are the archive's index and its long names.
		if name != "/" && name != "//" {
			if err := printSymbols(w, rest[header:header+size]); err != nil {
				return fmt.Errorf("member %q: %w", name, err)
			}
		}
		rest = rest[min(header+size+size%2, len(rest)):]
	}
	return nil
}

// definedSymbols are the global symbols an ELF or COFF object defines.
func definedSymbols(object []byte) ([]string, error) {
	var names []string
	if bytes.HasPrefix(object, []byte(elf.ELFMAG)) {
		f, err := elf.NewFile(bytes.NewReader(object))
		if err != nil {
			return nil, err
		}
		symbols, err := f.Symbols()
		if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
			return nil, err
		}
		for _, s := range symbols {
			if elf.ST_BIND(s.Info) != elf.STB_LOCAL && s.Section != elf.SHN_UNDEF {
				names = append(names, s.Name)
			}
		}
		return names, nil
	}
	f, err := pe.NewFile(bytes.NewReader(object))
	if err != nil {
		return nil, err
	}
	const external = 2 // IMAGE_SYM_CLASS_EXTERNAL
	for _, s := range f.Symbols {
		if s.StorageClass == external && s.SectionNumber != 0 {
			names = append(names, s.Name)
		}
	}
	return names, nil
}
