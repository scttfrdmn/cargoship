package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// unreadKeyError refuses keys, the keys a config file sets that CargoShip
// doesn't read (#3171), naming each with its line. Each used to be warned
// of on every run, or refused only by the commands it mattered to, by
// tiers: a misspelled safeguard key refused (#3048), a budget by the
// budget-checked commands (#1694), a security policy by the writers
// (#2318), and the rest only named. Set, none has an effect, so a key
// misspelled anywhere, or one a release before v0.58.0 took, is refused
// by every command, as a file that can't be parsed is. A key an alias or a
// merge (<<) brings into a section that doesn't read it is refused too, and
// the refusal says to share into each section only the keys it reads.
func unreadKeyError(keys []leafAt) error {
	named := make([]string, 0, len(keys))
	for _, k := range keys {
		named = append(named, fmt.Sprintf("%s (%s)", k.name(), k.at(k.key)))
	}
	what, it := "is not a key", "it"
	if len(keys) > 1 {
		what, it = "are not keys", "each"
	}
	msg := fmt.Sprintf("%s %s CargoShip reads, so setting %s has no effect: remove %s, or rename %s to the key you "+
		"meant ('cargoship config --generate' lists every key CargoShip reads)", joinAnd(named), what, it, it, it)
	// #3171 review: budget set refuses to run while the file sets a budget,
	// as every command does, so the keys come out of the file first.
	if slices.ContainsFunc(keys, func(k leafAt) bool {
		return k.path[0] == costControlSection && (len(k.path) < 2 || k.path[1] != "pricing")
	}) {
		msg += ". A budget is set in the budget store, not in the config file: note its values, remove its keys " +
			"from the file, then set it with 'cargoship budget set'"
	}
	if slices.ContainsFunc(keys, func(k leafAt) bool { return k.via != 0 }) {
		msg += ". An alias or merge (<<) brings every key of its block: share into each section only the keys it reads"
	}
	return unreadKeysError(msg)
}

// ErrUnreadKeys is the refusal of a config file that sets a key CargoShip
// doesn't read (#3171), as errors.Is finds it. The refusal states the way on,
// so a command that reports it adds no advice of its own.
var ErrUnreadKeys = errors.New("the config file sets a key CargoShip doesn't read")

// unreadKeysError is an ErrUnreadKeys refusal, with its own message.
type unreadKeysError string

func (e unreadKeysError) Error() string        { return string(e) }
func (e unreadKeysError) Is(target error) bool { return target == ErrUnreadKeys }

// joinAnd joins items as a list in prose: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
