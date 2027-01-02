package plant

// For the decode guard's build of GOOS=windows (#3251 delta review, 4(c)):
// alias, declared in plant.go, a file of every build, is Manifest, and this
// file spells no name of Manifest's.

type copiedW alias // want: defines copiedW as Manifest's struct

type embedsW struct {
	alias // want: which promotes Manifest's UnmarshalJSON
}

var _ = embedsW{}
