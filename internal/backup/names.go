package backup

import (
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A copy in the store has one of these names, and all that this package knows about a copy stands
// in its name. SYSTEM is the number that PostgreSQL gives to every new database. Each of them
// begins to count its log files from the start, so the names of the files alone would mix them up.
//
//	log.SYSTEM.FILE.gz              one finished file of the journal's log
//	base.SYSTEM.TIME.FILE.tar.gz    the whole database, which needs the log from FILE on
//	forge.TIME.tar.gz               the whole forge
type copies map[string]int64 // with the size of each

const form = "20060102T150405Z"

// base is what the name of a database copy says.
type base struct {
	name, system, start string
	at                  time.Time
}

func (c copies) bases() (found []base) {
	for name := range c {
		if parts := strings.Split(name, "."); parts[0] == "base" && len(parts) == 6 {
			if at, err := time.Parse(form, parts[2]); err == nil && len(parts[3]) == 24 {
				found = append(found, base{name, parts[1], parts[3], at})
			}
		}
	}
	return found
}

// newestBase returns the newest copy of a database that was begun before that time. Without a
// system, any database will do.
func (c copies) newestBase(system string, before time.Time) (newest base) {
	for _, b := range c.bases() {
		if (system == "" || b.system == system) && b.at.After(newest.at) && b.at.Before(before) {
			newest = b
		}
	}
	return newest
}

// needed returns the place in the log from which on the store needs it: the start of the oldest
// copy of this database. Without a copy, nobody can use the log, and the answer is "".
func (c copies) needed(system string) (from string) {
	for _, b := range c.bases() {
		if b.system == system && (from == "" || place(b.start) < from) {
			from = place(b.start)
		}
	}
	return from
}

func (c copies) newestForge(before time.Time) (name string, newest time.Time) {
	for candidate := range c {
		if rest, ours := strings.CutPrefix(candidate, "forge."); ours {
			if at, err := time.Parse(form, strings.TrimSuffix(rest, ".tar.gz")); err == nil && at.After(newest) && at.Before(before) {
				name, newest = candidate, at
			}
		}
	}
	return name, newest
}

// log returns the log files of one database, as the database calls them.
func (c copies) log(system string) (files []string) {
	for name := range c {
		if file, ours := strings.CutPrefix(name, "log."+system+"."); ours {
			files = append(files, strings.TrimSuffix(file, ".gz"))
		}
	}
	return files
}

// A file of the log has 24 digits: eight for the timeline, and 16 for the place in the log. Every
// restore begins a new timeline and goes on at the same place. A history file says where that was.
var finished = regexp.MustCompile(`^([0-9A-F]{24}|[0-9A-F]{8}\.history)\.gz$`)

func isHistory(file string) bool { return len(file) != 24 }

func place(file string) string { return file[8:24] }

// gaps returns the places that are missing among these files, between the first one that a restore
// needs and the last one that is there. A server that restores takes a missing file for the end of
// the log. It would stop there and say nothing.
func gaps(files []string, from string) (missing []string) {
	have, last := map[uint64]bool{}, uint64(0)
	for _, file := range files {
		if !isHistory(file) && place(file) >= from {
			at := number(place(file))
			have[at], last = true, max(last, at)
		}
	}
	for at := number(from); at < last; at++ {
		if !have[at] {
			missing = append(missing, fmt.Sprintf("%08X%08X", at>>8, at&0xFF))
		}
	}
	return missing
}

// number counts the files. One holds 16 MB, so the last eight digits go from 00 to FF only.
func number(place string) uint64 {
	high, _ := strconv.ParseUint(place[:8], 16, 64)
	low, _ := strconv.ParseUint(place[8:], 16, 64)
	return high<<8 + low
}

// readLog returns the finished files in the database's folder, oldest first, and the system that
// they belong to. A folder has the files of one database only.
func readLog(folder string) (files []os.DirEntry, system string, err error) {
	found, err := os.ReadDir(folder)
	if err != nil {
		return nil, "", err
	}
	newest := ""
	for _, entry := range found {
		if parts := finished.FindStringSubmatch(entry.Name()); parts != nil {
			files = append(files, entry)
			if !isHistory(parts[1]) {
				newest = entry.Name()
			}
		}
	}
	if newest == "" {
		return files, "", nil
	}
	system, err = systemOf(filepath.Join(folder, newest))
	return files, system, err
}

// systemOf reads the number of the database from the first page of a log file.
func systemOf(file string) (string, error) {
	packed, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer packed.Close()
	var head [32]byte
	content, err := gzip.NewReader(packed)
	if err == nil {
		_, err = io.ReadFull(content, head[:])
	}
	if err != nil {
		return "", fmt.Errorf("%s is damaged: %w", file, err)
	}
	return strconv.FormatUint(binary.LittleEndian.Uint64(head[24:]), 10), nil
}
