package pricing

import (
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// RetrievalCost is what reading objects of one storage class back costs
// (#1442): the restore requests an archive class bills, one per object, and
// the per-GB retrieval fee, each at list prices and net of a contract.
type RetrievalCost struct {
	// Requests is the restore requests' cost: a RestoreObject per GLACIER or
	// DEEP_ARCHIVE object, priced by tier. It is zero for the other classes,
	// which are read without a restore.
	Requests Amount
	// PerGB is the per-GB retrieval fee: an archive class's restore, by tier,
	// or the flat fee GLACIER_IR, STANDARD_IA and ONEZONE_IA bill per GB read.
	PerGB Amount
	// Applied names the discounts and price overrides that changed a price.
	Applied []string
}

// Total is the requests and the per-GB fee together.
func (r RetrievalCost) Total() Amount {
	return r.Requests.Plus(r.PerGB)
}

// Retrieval prices reading sizeGB, in objects objects of class, back at a
// restore tier ("Expedited", "Standard" or "Bulk"; the classes read without a
// restore ignore it), net of c. The prices are the fallback table's:
// CargoShip doesn't read retrieval prices from the Price List (#1391).
//
// It is the one place a retrieval is priced: the restore and browse
// pre-flight (s3.GlacierRestorer.Check, which --max-restore-cost is checked
// against) and the cost calculator's restore estimates both call it, so they
// agree. A retrieval_per_gb override replaces the per-GB fee, not the
// requests'; a retrieval discount takes its percent off both.
func (c *Contract) Retrieval(class config.StorageClass, tier string, objects int, sizeGB float64) RetrievalCost {
	var out RetrievalCost
	note := func(r Rate) {
		if r.Override || r.Net != r.List {
			out.Applied = MergeNames(out.Applied, r.Applied...)
		}
	}
	perGB := c.Rate(class, pricingfallback.ComponentRetrieval, "", pricingfallback.RetrievalPricePerGB(class, tier))
	out.PerGB = perGB.Cost(sizeGB)
	note(perGB)
	if pricingfallback.NeedsRestore(class) {
		req := c.Rate(class, pricingfallback.ComponentRetrieval, VerbRestoreRequest, pricingfallback.RestoreRequestPrice(class, tier))
		out.Requests = req.Cost(float64(objects) / 1000)
		note(req)
	}
	return out
}
