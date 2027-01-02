// Package plant holds, for the decode guard (TestTheDecodeGuardFlagsEachForm),
// each form of a decode that skips a manifest's checks, each on a line
// that says what the guard flags it as (in a want comment), and forms it
// mustn't flag. It is never built but by go list.
package plant

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"encoding/xml"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifest/testdata/decodeguard/holder"
)

type env struct {
	Manifest manifest.Manifest
	Name     string
}

type embeds struct {
	manifest.Manifest // want: embeds github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	Extra             string
}

type embedsPointer struct {
	*manifest.Manifest // want: embeds *github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
}

type embedsAnEmbedder struct {
	embeds // want: embeds github.com/scttfrdmn/cargoship/pkg/manifest/testdata/decodeguard/plant.embeds
}

type copied manifest.Manifest // want: defines copied as Manifest's struct

type alias = manifest.Manifest

// tryDecode decodes into a type parameter, which no static type names: a
// limit of the guard, which flags its instantiation with a Manifest alone.
func tryDecode[T any](data []byte) (T, error) {
	var v T
	err := json.Unmarshal(data, &v)
	return v, err
}

// decodeGob is a generic decoder whose name starts in lower case (#3251
// delta review, 4(b)).
func decodeGob[T any](data []byte) (T, error) {
	var v T
	err := gob.NewDecoder(bytes.NewReader(data)).Decode(&v)
	return v, err
}

// unmarshalInto is a decoder whose name starts in lower case.
func unmarshalInto(data []byte, v any) error { return json.Unmarshal(data, v) }

// forms decodes data each way.
func forms(data []byte, envs []env, ms []manifest.Manifest, byName map[string]*manifest.Manifest) {
	var e env
	_ = json.Unmarshal(data, &e.Manifest) // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	_ = json.Unmarshal(data, &ms[0])      // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	for i := range envs {
		_ = json.Unmarshal(data, &envs[i]) // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest/testdata/decodeguard/plant.env
	}
	for _, m := range byName {
		_ = json.Unmarshal(data, m) // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	}
	_ = json.Unmarshal(data, holder.Make())               // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest/testdata/decodeguard/holder.Held
	_ = json.Unmarshal(data, &local{})                    // want: plant.local, which holds a Manifest
	_ = json.Unmarshal(data, &holder.Held{})              // want: holder.Held, which holds a Manifest, with Unmarshal
	_ = json.NewDecoder(bytes.NewReader(data)).Decode(&e) // want: plant.env, which holds a Manifest, with Decode
	_ = gob.NewDecoder(bytes.NewReader(data)).Decode(&ms) // want: *[]github.com/scttfrdmn/cargoship/pkg/manifest.Manifest, which holds a Manifest, with Decode
	_ = xml.Unmarshal(data, &byName)                      // want: *map[string]*github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	_ = json.Unmarshal(data, (*copied)(&ms[0]))           // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest/testdata/decodeguard/plant.copied
	_ = json.Unmarshal(data, &struct{ M *alias }{})       // want: which holds a Manifest, with Unmarshal
	_, _ = tryDecode[manifest.Manifest](data)             // want: instantiates tryDecode with github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	_, _ = manifest.FromViewJSON(data, nil)               // want: uses manifest.FromViewJSON outside pkg/manifestcache
	_, _ = manifest.FromIdentityJSON(data)                // want: uses manifest.FromIdentityJSON outside pkg/manifestcache
	// #3251 delta review, 4(a): through an explicit conversion to an
	// interface; 4(b): with a decoder whose name starts in lower case.
	_ = json.NewDecoder(bytes.NewReader(data)).Decode(any(&e)) // want: plant.env, which holds a Manifest, with Decode
	_ = json.Unmarshal(data, any(any(&ms[0])))                 // want: decodes into a *github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	_, _ = decodeGob[manifest.Manifest](data)                  // want: instantiates decodeGob with github.com/scttfrdmn/cargoship/pkg/manifest.Manifest
	_ = unmarshalInto(data, &e)                                // want: plant.env, which holds a Manifest, with unmarshalInto
	_ = embedsPointer{}
	_ = embedsAnEmbedder{}

	// Not flagged: the entry point, and decodes into what holds no Manifest.
	_, _ = manifest.FromJSON(data)
	var raw struct {
		Manifest json.RawMessage
		Name     string
	}
	_ = json.Unmarshal(data, &raw)
	_, _ = tryDecode[string](data)
}

var _ = forms
