package encryption

import "regexp"

// keyARNPrefix is a KMS key ARN up to its key ID, in any partition (aws,
// aws-cn, aws-us-gov, aws-iso-b, aws-eusc, ...):
// arn:PARTITION:kms:REGION:ACCOUNT:key/. A region's first part isn't always
// two letters (eusc-de-east-1, #2430 review).
const keyARNPrefix = `arn:aws(-[a-z]+)*:kms:[a-z]+(-[a-z]+)+-[0-9]+:[0-9]{12}:key/`

// keyIDShape is a key ID as KMS assigns one: a UUID or, for a multi-Region
// key, mrk- and 32 hex digits.
const keyIDShape = `([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|mrk-[0-9a-f]{32})`

var (
	keyARN       = regexp.MustCompile(`^` + keyARNPrefix + `[A-Za-z0-9-]+$`)
	keyNameShape = regexp.MustCompile(`^(` + keyARNPrefix + `)?` + keyIDShape + `$`)
)

// IsKeyARN reports whether s is a KMS key ARN, in any partition: not an
// alias or alias ARN, which IAM never matches a key's ARN by (#1651).
func IsKeyARN(s string) bool {
	return keyARN.MatchString(s)
}

// IsKeyName reports whether s names one KMS key as KMS names it: by its key
// ARN, in any partition, or its key ID, the key ID shaped as KMS assigns one
// (#2416). An alias doesn't, nor does anything else. It is stricter than
// NamesOneKey, which takes any word without a colon or slash as a key ID.
func IsKeyName(s string) bool {
	return keyNameShape.MatchString(s)
}
