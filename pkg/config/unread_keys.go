package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// unreadKeyError refuses keys, sorted, the keys a config file sets that
// CargoShip doesn't read (#3171), naming each with its line. Each used to
// be warned of on every run, or refused only by the commands it mattered
// to, by tiers: a misspelled safeguard key refused (#3048), a budget by the
// budget-checked commands (#1694), a security policy by the writers
// (#2318), and the rest only named. Set, none has an effect, so a key
// misspelled anywhere, or one a release before v0.58.0 took, is refused
// by every command, as a file that can't be parsed is. A key an alias or a
// merge (<<) brings into a section that doesn't read it is refused too, and
// the refusal says to share into each section only the keys it reads.
func unreadKeyError(lv leaves, keys []string) error {
	named := make([]string, 0, len(keys))
	for _, k := range keys {
		named = append(named, fmt.Sprintf("%s (%s)", k, lv.whereKey(k)))
	}
	what, it := "is not a key", "it"
	if len(keys) > 1 {
		what, it = "are not keys", "each"
	}
	msg := fmt.Sprintf("%s %s CargoShip reads, so setting %s has no effect: remove %s, or rename %s to the key you "+
		"meant ('cargoship config --generate' lists every key CargoShip reads)", joinAnd(named), what, it, it, it)
	if slices.ContainsFunc(keys, func(k string) bool {
		return strings.HasPrefix(k, costControlSection+".") && !strings.HasPrefix(k, pricingSection+".")
	}) {
		msg += ". A budget is set in the budget store, with 'cargoship budget set', not in the config file"
	}
	if slices.ContainsFunc(keys, func(k string) bool { return lv.via[k] != 0 }) {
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

// inReadSection reports whether key is in a section that holds read keys
// (aws, storage, security, magika, cost_control), or is a read key itself,
// as the format floor is.
func inReadSection(key string) bool {
	top, _, _ := strings.Cut(key, ".")
	return slices.ContainsFunc(readKeys, func(r string) bool { return r == top || strings.HasPrefix(r, top+".") })
}

// templated reports whether key is in a YAML template: under, or at, a
// node written in place (not reached through an alias or merge key) that
// carries an anchor an alias or merge key uses, in referenced. A key
// reached through an alias is the alias's key's, and isn't templated by the
// anchor it reaches, so a top-level regoin: *r is refused.
func (l leaves) templated(key string, referenced map[*yaml.Node]bool) bool {
	for p := key; ; {
		n := l.maps[p]
		if n == nil {
			n = l.nodes[p]
		}
		if n != nil && l.via[p] == 0 && n.Anchor != "" && referenced[n] {
			return true
		}
		i := strings.LastIndex(p, ".")
		if i < 0 {
			return false
		}
		p = p[:i]
	}
}

// aliasedNodes returns the nodes an alias under root names: the anchors an
// alias or merge key uses. It walks the document as written, not through
// the aliases, so each node is visited once.
func aliasedNodes(root *yaml.Node) map[*yaml.Node]bool {
	out := map[*yaml.Node]bool{}
	stack := []*yaml.Node{root}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == nil {
			continue
		}
		if n.Kind == yaml.AliasNode {
			out[n.Alias] = true
			continue
		}
		stack = append(stack, n.Content...)
	}
	return out
}

// whereKey names the line of key itself for a refusal, and the alias's or
// merge key's when key is reached through one.
func (l leaves) whereKey(key string) string {
	k := l.keys[key]
	if k == nil {
		return "line unknown"
	}
	return l.where(key, k)
}

// joinAnd joins items as a list in prose: "a", "a and b", "a, b and c".
func joinAnd(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}
