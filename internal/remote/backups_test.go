package remote_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sanad.internal/internal/remote"
)

const (
	system = "7520000000000000001"
	start  = "000000010000000A00000010"
)

// backupKey gives a backup process access to the same store that the merge service has.
func (s store) backupKey() remote.Folder {
	s.Helper()
	login := remote.Login(filepath.Join(s.TempDir(), "backup"))
	folder := remote.Folder{Host: at, Path: "sanad-recovery/lab", Door: remote.Backups}
	changed, err := login.Install(ctx, folder)
	if err != nil || !strings.Contains(changed, "sanad-backup-gate.sh") {
		s.Fatalf("%v: %s", err, changed)
	}
	if changed, err = login.Install(ctx, folder); err != nil || changed != "" {
		s.Fatalf("the second time: %v: %s", err, changed)
	}
	folder.Path, folder.Login = folder.Path+"/backups", login
	return folder
}

func add(folder remote.Folder, name, content string) error {
	sum := sha256.Sum256([]byte(content))
	_, err := folder.Ask(ctx, strings.NewReader(content), "backup-add", name, hex.EncodeToString(sum[:]))
	return err
}

func names(t *testing.T, folder remote.Folder) (found []string) {
	t.Helper()
	list, err := folder.Ask(ctx, nil, "backup-list")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(list) {
		found = append(found, strings.Fields(line)[0])
	}
	slices.Sort(found)
	return found
}

func TestABackupIsAddedAndNeverReplaced(t *testing.T) {
	s := newStore(t)
	folder := s.backupKey()
	if found := names(t, folder); len(found) != 0 {
		t.Fatal(found)
	}
	log := "log." + system + "." + start + ".gz"
	for _, name := range []string{log, "log." + system + "." + start[:23] + "F.gz", "log." + system + ".00000002.history.gz",
		"base." + system + ".20261223T101500Z." + start + ".tar.gz", "forge.20261223T101500Z.tar.gz"} {
		if err := add(folder, name, "what is in "+name); err != nil {
			t.Fatal(err)
		}
	}
	list := must[string](t)(folder.Ask(ctx, nil, "backup-list"))
	if want := fmt.Sprintf("%s %d", log, len("what is in "+log)); !strings.Contains(list, want) || strings.Count(list, "\n") != 4 {
		t.Fatalf("%q is not in %q", want, list)
	}
	if err := add(folder, log, "what is in "+log); err != nil { // the answer got lost, so it comes again
		t.Fatal(err)
	}
	if err := add(folder, log, "something else"); err == nil || !strings.Contains(err.Error(), "there is another") {
		t.Fatal(err)
	}
	if _, err := folder.Ask(ctx, strings.NewReader("half"), "backup-add", "forge.20261224T101500Z.tar.gz", strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "not arrived") {
		t.Fatal(err)
	}
	if left := s.sh("cat sanad-recovery/lab/backups/" + log + "; ls sanad-recovery/lab/backups/incoming"); left != "what is in "+log {
		t.Fatal(left)
	}
	if room := must[string](t)(folder.Ask(ctx, nil, "backup-room")); room == "" || strings.Trim(room, "0123456789") != "" {
		t.Fatal(room)
	}
}

func TestTheBackupKeyCanDoNothingElse(t *testing.T) {
	s := newStore(t)
	folder := s.backupKey()
	if err := add(folder, "forge.20261223T101500Z.tar.gz", "the forge"); err != nil {
		t.Fatal(err)
	}
	before, digest := s.everything(), strings.Repeat("a", 64)
	merging := s.login
	for _, request := range []string{
		"", "sh", "wc -c .ssh/authorized_keys", "cat sanad-recovery/lab/backups/forge.20261223T101500Z.tar.gz", "rm sanad-recovery/lab/backups/nobody",
		"backup-list 'sanad-recovery/other/backups'", "backup-list 'sanad-recovery/lab/images'", "backup-list 'sanad-recovery/lab/backups'; id", "backup-list 'sanad-recovery/lab/backups' x",
		"backup-add 'sanad-recovery/lab/backups' ../ledger.git/HEAD " + digest, "backup-add 'sanad-recovery/lab/backups' forge.tar.gz " + digest,
		"backup-add 'sanad-recovery/lab/backups' .ssh " + digest, "backup-add 'sanad-recovery/lab/backups' forge.20261223T101500Z.tar.gz\nx " + digest,
		"backup-add 'sanad-recovery/lab/backups' x\nforge.20261223T101500Z.tar.gz " + digest, "backup-add 'sanad-recovery/lab/backups' forge.20261224T101500Z.tar.gz $(id)",
		"backup-add 'sanad-recovery/lab/backups' forge.20261224T101500Z.tar.gz", "backup-tidy 'sanad-recovery/lab/backups' forge.20261223T101500Z.tar.gz",
		"git-upload-pack 'sanad-recovery/lab/ledger.git'", "git-receive-pack 'sanad-recovery/lab/ledger.git'", "image-list 'sanad-recovery/lab/images'", "scp -f .ssh", "internal-sftp",
	} {
		s.login = folder.Login
		if out, err := s.ask(strings.NewReader("x"), request); err == nil || out != "" {
			t.Errorf("%q: %q", request, out)
		}
	}
	// And the merge service's key knows nothing of the backups.
	s.login = merging
	for _, request := range []string{"backup-list 'sanad-recovery/lab/backups'", "backup-tidy 'sanad-recovery/lab/backups'"} {
		if out, err := s.ask(nil, request); err == nil || out != "" {
			t.Errorf("%q: %q", request, out)
		}
	}
	if after := s.everything(); after != before {
		t.Errorf("something has changed:\n%s\n%s", before, after)
	}
	lines := strings.Split(s.sh("cat .ssh/authorized_keys"), "\n")
	if !slices.Contains(lines, owner) || !slices.Contains(lines, neighbor) || len(lines) != 6 {
		t.Errorf("%d lines: %q", len(lines), lines)
	}
}

func TestOldBackupsGoOnlyWhenNothingNeedsThem(t *testing.T) {
	s := newStore(t)
	folder := s.backupKey()
	const other = "7520000000000000002"
	base := func(system, day, start string) string {
		return "base." + system + ".202612" + day + "T020000Z." + start + ".tar.gz"
	}
	log := func(system, file string) string { return "log." + system + "." + file + ".gz" }
	age := map[string]int{ // in days
		base(system, "10", "000000010000000000000003"): 13, base(system, "15", "000000010000000000000009"): 8,
		base(system, "20", "00000002000000010000000A"): 3, base(system, "22", "000000020000000100000020"): 1,
		"forge.20261201T020000Z.tar.gz": 22, "forge.20261202T020000Z.tar.gz": 21, "forge.20261203T020000Z.tar.gz": 20, // nobody has made a newer one
		log(system, "000000010000000000000002"): 13, log(system, "000000010000000000000009"): 8, log(system, "0000000100000000000000FF"): 8,
		log(system, "00000002.history"):         9,
		log(system, "000000010000000100000009"): 8, // before the start of the oldest copy that stays
		log(system, "00000001000000010000000A"): 8, // where it starts, although on the timeline before
		log(system, "00000002000000010000000B"): 8, log(system, "000000020000000100000021"): 1,
		log(other, "000000010000000000000001"): 9, log(other, "000000010000000000000002"): 1, // its database is gone, and its copies as well
	}
	for name := range age {
		if err := add(folder, name, name); err != nil {
			t.Fatal(err)
		}
	}
	for name, days := range age {
		s.sh(fmt.Sprintf("cd sanad-recovery/lab/backups && touch -t \"$(date -v-%dd +%%Y%%m%%d%%H%%M 2>/dev/null || date -d '%d days ago' +%%Y%%m%%d%%H%%M)\" %s", days, days, name))
	}
	if _, err := folder.Ask(ctx, nil, "backup-tidy"); err != nil {
		t.Fatal(err)
	}
	want := []string{base(system, "20", "00000002000000010000000A"), base(system, "22", "000000020000000100000020"),
		"forge.20261202T020000Z.tar.gz", "forge.20261203T020000Z.tar.gz", log(system, "00000002.history"),
		log(system, "00000001000000010000000A"), log(system, "00000002000000010000000B"), log(system, "000000020000000100000021"), log(other, "000000010000000000000002")}
	slices.Sort(want)
	if found := names(t, folder); !slices.Equal(found, want) {
		t.Errorf("found\n%s\nand not\n%s", strings.Join(found, "\n"), strings.Join(want, "\n"))
	}
}
