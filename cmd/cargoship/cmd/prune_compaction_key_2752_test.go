package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestBaseKeyErrorNamesTheKeyTheBaseAndBothFlags pins #2752's refusal: it
// names the version, the key and the object that shows it, the chain's base
// and what it shows, and both flags that vouch, once a change of key.
func TestBaseKeyErrorNamesTheKeyTheBaseAndBothFlags(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:111122223333:key/theirs"
	tests := []struct {
		name  string
		err   baseKeyError
		shows string
	}{
		{name: "the base shows another key",
			err:   baseKeyError{baseKey: "arn:aws:kms:us-east-1:111122223333:key/ours", baseObject: "ds/uploads/v1/files/a"},
			shows: "version v1, the base of its chain, shows its data under KMS key arn:aws:kms:us-east-1:111122223333:key/ours (s3://b/ds/uploads/v1/files/a)"},
		{name: "the base shows no key",
			shows: "version v1, the base of its chain, shows none of its data under a KMS key"},
		{name: "the base's key can't be shown", err: baseKeyError{unshown: errors.New("cargoship-test 2752: boom")},
			shows: "version v1, the base of its chain, shows no KMS key of its data, as a HEAD of its data failed: cargoship-test 2752: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := tt.err
			e.bucket, e.upload, e.key, e.object, e.base = "b", "v2", key, "ds/uploads/v2/files/x", "v1"
			e.why = "no --kms-key-id is given"
			msg := e.Error()
			assert.Contains(t, msg, "its compaction would be stored under KMS key "+key+", the key its own data is "+
				"stored under (s3://b/ds/uploads/v2/files/x)")
			assert.Contains(t, msg, tt.shows)
			assert.Contains(t, msg, "(#2752)")
			assert.Contains(t, msg, "The operator doesn't vouch for it: no --kms-key-id is given.")
			assert.Contains(t, msg, "pass --kms-key-id "+key+" or --trust-manifest-key "+key+
				": either is needed once a change of key")
			assert.Contains(t, msg, "find out who stored version v2 before you prune")
		})
	}
}

// TestPruneDataKeysNamesKey pins the match --trust-manifest-key's keys make
// with a key S3 reports (#2752): an ARN and the bare key ID it ends in are
// one key; an alias names no key.
func TestPruneDataKeysNamesKey(t *testing.T) {
	const arn = "arn:aws:kms:us-east-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	tests := []struct {
		name  string
		keys  pruneDataKeys
		names bool
	}{
		{name: "the ARN", keys: pruneDataKeys{keys: manifestKeys{arn}}, names: true},
		{name: "the bare key ID", keys: pruneDataKeys{keys: manifestKeys{"1234abcd-12ab-34cd-56ef-1234567890ab"}}, names: true},
		{name: "another key", keys: pruneDataKeys{keys: manifestKeys{"arn:aws:kms:us-east-1:111122223333:key/other"}}},
		{name: "an alias", keys: pruneDataKeys{aliases: []string{"alias/x"}}},
		{name: "none", keys: pruneDataKeys{none: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.names, tt.keys.namesKey(arn))
		})
	}
}
