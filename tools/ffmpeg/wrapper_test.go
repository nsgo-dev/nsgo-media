package main

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestZigMarch checks the CPU Zig is given for the ones libaom, OpenH264
// and libopus ask Clang for.
func TestZigMarch(t *testing.T) {
	for flag, want := range map[string][]string{
		"-march=armv8-a":             nil,
		"-march=armv8-a+crc":         {"-mcpu=generic+v8a+crc"},
		"-march=armv8.2-a+dotprod":   {"-mcpu=generic+v8_2a+dotprod"},
		"-march=armv8.2-a+sve+sve2":  {"-mcpu=generic+v8_2a+sve+sve2"},
		"-march=armv8.2-a+i8mm+bf16": {"-mcpu=generic+v8_2a+i8mm+bf16"},
		"-march=armv9-a":             {"-mcpu=generic+v9a"},
	} {
		got := ccArgs("aarch64-linux-gnu.2.34", []string{flag})
		if base := ccArgs("aarch64-linux-gnu.2.34", nil); !slices.Equal(got, append(base, want...)) && !slices.Equal(got, append(slices.Clone(want), base...)) {
			t.Errorf("%s became %q, not %q", flag, got, want)
		}
		if got := ccArgs("x86_64-linux-gnu.2.34", []string{flag}); !slices.Contains(got, flag) {
			t.Errorf("%s was changed for x86-64: %q", flag, got)
		}
	}
}

// TestNM checks that nm prints what the ARM64 COFF objects of an archive
// define, whether a name is in the symbol or in the string table, and
// leaves out locals and references. FFmpeg's Windows export lists are made
// of it: an empty one exports every symbol.
func TestNM(t *testing.T) {
	object := func(symbols ...pe.COFFSymbol) []byte {
		const long = "a_name_in_the_string_table"
		var b bytes.Buffer
		binary.Write(&b, binary.LittleEndian, pe.FileHeader{
			Machine: pe.IMAGE_FILE_MACHINE_ARM64, NumberOfSections: 1,
			PointerToSymbolTable: 20 + 40, NumberOfSymbols: uint32(len(symbols)),
		})
		binary.Write(&b, binary.LittleEndian, pe.SectionHeader32{Name: [8]uint8{'.', 't', 'e', 'x', 't'}})
		binary.Write(&b, binary.LittleEndian, symbols)
		binary.Write(&b, binary.LittleEndian, uint32(4+len(long)+1))
		b.WriteString(long + "\x00")
		return b.Bytes()
	}
	short := func(name string, section int16, class uint8) pe.COFFSymbol {
		s := pe.COFFSymbol{SectionNumber: section, StorageClass: class}
		copy(s.Name[:], name)
		return s
	}
	var archive bytes.Buffer
	archive.WriteString("!<arch>\n")
	member := func(name string, data []byte) {
		fmt.Fprintf(&archive, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "644", len(data))
		archive.Write(data)
		if len(data)%2 == 1 {
			archive.WriteByte('\n')
		}
	}
	member("/", make([]byte, 5))
	member("//", []byte("some_long_member_name.o/\n"))
	member("a.o/", object(short("av_a", 1, 2), short("local", 1, 3), short("extern", 0, 2)))
	member("/0", object(pe.COFFSymbol{Name: [8]uint8{4: 4}, SectionNumber: 1, StorageClass: 2}))
	path := filepath.Join(t.TempDir(), "lib.a")
	if err := os.WriteFile(path, archive.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := nm(&out, []string{"--defined-only", "-g", path}); code != 0 {
		t.Fatalf("nm exits with %d", code)
	}
	if want := "0000000000000000 T av_a\n0000000000000000 T a_name_in_the_string_table\n"; out.String() != want {
		t.Errorf("nm prints %q, not %q", out.String(), want)
	}
}
