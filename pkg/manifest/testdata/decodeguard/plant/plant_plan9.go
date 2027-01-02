package plant

// For a build of GOOS=plan9, which the decode guard doesn't type-check
// (#3251 delta review, 4(c)): it spells alias, a Manifest declared in
// plant.go, so the guard can't judge it, and says so.

type copiedP alias

var _ = copiedP{}
