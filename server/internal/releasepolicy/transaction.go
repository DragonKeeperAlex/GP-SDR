package releasepolicy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type Transaction struct{ Current, Prepared, Backup, Failed, Phase, OriginalIdentity string }
type Swap func(string, string) error

func save(path string, t Transaction) error {
	data, e := json.Marshal(t)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if e = os.Rename(path+".tmp", path); e != nil {
		return e
	}
	d, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func exists(path string) bool { _, e := os.Lstat(path); return e == nil }

// Recover resolves an interrupted atomic exchange using directory identities,
// including a process death after the exchange but before the next journal write.
func Recover(journal string, swap Swap) (bool, error) {
	raw, e := os.ReadFile(journal)
	if os.IsNotExist(e) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	var t Transaction
	if e = json.Unmarshal(raw, &t); e != nil {
		return false, e
	}
	if t.Phase == "committed" || t.Phase == "rolled-back" {
		return false, nil
	}
	if !validPaths(t) || t.OriginalIdentity == "" {
		return false, errors.New("invalid update recovery journal")
	}
	currentID, _ := fileIdentity(t.Current)
	if currentID == t.OriginalIdentity {
		t.Phase = "rolled-back"
		return false, save(journal, t)
	}
	location := ""
	for _, path := range []string{t.Prepared, t.Backup} {
		id, _ := fileIdentity(path)
		if id == t.OriginalIdentity {
			location = path
			break
		}
	}
	if location == "" {
		return false, errors.New("original rollback application cannot be identified; files preserved")
	}
	if exists(t.Current) {
		if exists(t.Failed) {
			return false, errors.New("failed-bundle destination already exists")
		}
		if e = swap(t.Current, location); e != nil {
			return false, e
		}
		if e = os.Rename(location, t.Failed); e != nil {
			return true, e
		}
	} else if e = os.Rename(location, t.Current); e != nil {
		return false, e
	}
	t.Phase = "rolled-back"
	return true, save(journal, t)
}
func validPaths(t Transaction) bool {
	seen := map[string]bool{}
	parent := filepath.Dir(t.Current)
	for _, path := range []string{t.Current, t.Prepared, t.Backup, t.Failed} {
		if !filepath.IsAbs(path) || filepath.Dir(path) != parent || seen[path] {
			return false
		}
		seen[path] = true
	}
	return true
}

// Install rechecks publisher/version before an atomic exchange. The original
// launch path always names either the old or verified new app, even if killed.
func Install(journal string, t Transaction, verify func(string) error, launch func(string) error, swap Swap, checkpoint func(string) error) error {
	if _, e := Recover(journal, swap); e != nil {
		return e
	}
	if !validPaths(t) || exists(t.Backup) || exists(t.Failed) {
		return errors.New("unsafe or occupied transaction paths")
	}
	if e := verify(t.Prepared); e != nil {
		return e
	}
	identity, e := fileIdentity(t.Current)
	if e != nil {
		return e
	}
	t.OriginalIdentity = identity
	t.Phase = "prepared"
	if e = save(journal, t); e != nil {
		return e
	}
	if e = checkpoint(t.Phase); e != nil {
		return e
	}
	if e = swap(t.Current, t.Prepared); e != nil {
		return e
	}
	if e = checkpoint("exchanged-before-journal"); e != nil {
		return e
	}
	t.Phase = "exchanged"
	if e = save(journal, t); e != nil {
		return e
	}
	if e = checkpoint(t.Phase); e != nil {
		return e
	}
	if e = os.Rename(t.Prepared, t.Backup); e != nil {
		return e
	}
	t.Phase = "backed-up"
	if e = save(journal, t); e != nil {
		return e
	}
	if e = checkpoint(t.Phase); e != nil {
		return e
	}
	t.Phase = "committed"
	if e = save(journal, t); e != nil {
		return e
	}
	if e = checkpoint(t.Phase); e != nil {
		return e
	}
	if e = launch(t.Current); e != nil {
		t.Phase = "backed-up"
		_ = save(journal, t)
		_, _ = Recover(journal, swap)
		return e
	}
	return nil
}
