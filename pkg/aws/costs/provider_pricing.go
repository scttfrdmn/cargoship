// Package costs provides S3-compatible storage provider pricing models
// Issue #170 Phase 3: Support for Wasabi, Backblaze B2, MinIO, etc.
package costs

import (
	"fmt"
	"strings"
)

// StorageProvider represents an S3-compatible storage provider
type StorageProvider string

const (
	ProviderAWS         StorageProvider = "aws"
	ProviderWasabi      StorageProvider = "wasabi"
	ProviderBackblazeB2 StorageProvider = "b2"
	ProviderMinIO       StorageProvider = "minio"
	ProviderCustom      StorageProvider = "custom"
)

// ProviderPricing defines pricing structure for a storage provider
type ProviderPricing struct {
	Provider              StorageProvider
	Name                  string
	StoragePricePerTB     float64 // Monthly storage cost per TB
	HasMonitoringFees     bool    // Whether provider charges monitoring fees
	MonitoringFeePerK     float64 // Monitoring fee per 1000 objects (if applicable)
	HasMinimumSizePenalty bool    // Whether provider has minimum object size penalties
	EgressPricePerGB      float64 // Data transfer out price per GB
	GetRequestCostPerK    float64 // GET request cost per 1000 requests
	PutRequestCostPerK    float64 // PUT request cost per 1000 requests
	ListRequestCostPerK   float64 // LIST request cost per 1000 requests
}

// GetProviderPricing returns the flat rates CargoShip prices an S3-compatible
// provider other than AWS with, and nil for AWS. AWS is priced through the
// Calculator: live from the AWS Price List first, the canonical table in
// pkg/aws/pricingfallback second, net of the contract pricing (#1397). This
// table had flat AWS rates of its own, one GET and one LIST price for every
// class, which no contract or warning reached; pricing has one table (#237).
//
// The other providers' rates are CargoShip's own, not read from the provider
// and not dated: see Describe. A provider it has no rates for (custom) is
// priced at $0.
func GetProviderPricing(provider StorageProvider, region string) *ProviderPricing {
	switch provider {
	case ProviderAWS:
		return nil

	case ProviderWasabi:
		return &ProviderPricing{
			Provider:              ProviderWasabi,
			Name:                  "Wasabi",
			StoragePricePerTB:     5.99,
			HasMonitoringFees:     false,
			MonitoringFeePerK:     0,
			HasMinimumSizePenalty: false,
			EgressPricePerGB:      0, // Free egress
			GetRequestCostPerK:    0, // Included
			PutRequestCostPerK:    0, // Included
			ListRequestCostPerK:   0, // Included
		}

	case ProviderBackblazeB2:
		return &ProviderPricing{
			Provider:              ProviderBackblazeB2,
			Name:                  "Backblaze B2",
			StoragePricePerTB:     5.00,
			HasMonitoringFees:     false,
			MonitoringFeePerK:     0,
			HasMinimumSizePenalty: false,
			EgressPricePerGB:      0.01,  // $0.01/GB egress
			GetRequestCostPerK:    0.004, // $0.004 per 1K (Class B transactions)
			PutRequestCostPerK:    0.004, // $0.004 per 1K (Class C transactions)
			ListRequestCostPerK:   0.004, // $0.004 per 1K (Class B transactions)
		}

	case ProviderMinIO:
		return &ProviderPricing{
			Provider:              ProviderMinIO,
			Name:                  "MinIO (Self-Hosted)",
			StoragePricePerTB:     0, // Self-hosted, no cloud storage costs
			HasMonitoringFees:     false,
			MonitoringFeePerK:     0,
			HasMinimumSizePenalty: false,
			EgressPricePerGB:      0, // Self-hosted
			GetRequestCostPerK:    0, // Self-hosted
			PutRequestCostPerK:    0, // Self-hosted
			ListRequestCostPerK:   0, // Self-hosted
		}

	default:
		// custom: CargoShip has no rates for it. It was priced with storage at
		// $0 and AWS's flat request rates.
		return &ProviderPricing{Provider: ProviderCustom, Name: "Custom S3-compatible provider"}
	}
}

// CalculateProviderStorageCost calculates storage cost for a provider. The
// product is rounded (float64), as in pricing.Rate.Cost: a caller summing it
// otherwise had it fused into the sum on arm64, so a bucket's storage summed
// across its classes differed in its last bits from the same storage summed
// elsewhere, and chunking a Wasabi bucket saved 2e-16 a month (#2556).
func (p *ProviderPricing) CalculateProviderStorageCost(sizeGB float64) float64 {
	sizeTB := sizeGB / 1024
	return float64(sizeTB * p.StoragePricePerTB)
}

// CalculateProviderRequestCost calculates request costs for a provider
func (p *ProviderPricing) CalculateProviderRequestCost(getRequests, putRequests, listRequests int) float64 {
	getCost := (float64(getRequests) / 1000.0) * p.GetRequestCostPerK
	putCost := (float64(putRequests) / 1000.0) * p.PutRequestCostPerK
	listCost := (float64(listRequests) / 1000.0) * p.ListRequestCostPerK
	return getCost + putCost + listCost
}

// CalculateProviderMonitoringCost calculates monitoring fees for a provider
func (p *ProviderPricing) CalculateProviderMonitoringCost(objectCount int64) float64 {
	if !p.HasMonitoringFees {
		return 0
	}
	return float64((float64(objectCount) / 1000.0) * p.MonitoringFeePerK) // rounded, as the storage cost is (#2556)
}

// Describe says how p prices a bucket (#1397): CargoShip's own flat rates for
// the provider, which it doesn't read from the provider and which contract
// pricing (cost_control.pricing, AWS's) never changes.
func (p *ProviderPricing) Describe() string {
	switch p.Provider {
	case ProviderMinIO:
		return p.Name + ": no cloud charges, so every cost is $0"
	case ProviderCustom:
		return p.Name + ": CargoShip has no rates for it, so every cost is $0; only the object counts and the chunk projection mean anything"
	}
	rates := []string{fmt.Sprintf("$%.2f per TB-month", p.StoragePricePerTB)}
	if p.GetRequestCostPerK == 0 && p.PutRequestCostPerK == 0 && p.ListRequestCostPerK == 0 {
		rates = append(rates, "requests included")
	} else {
		rates = append(rates, fmt.Sprintf("$%g per 1,000 GET, $%g per 1,000 PUT, $%g per 1,000 LIST",
			p.GetRequestCostPerK, p.PutRequestCostPerK, p.ListRequestCostPerK))
	}
	return fmt.Sprintf("%s: CargoShip's built-in flat rates (%s), not read from %s and not checked against its price list; cost_control.pricing applies only to AWS",
		p.Name, strings.Join(rates, "; "), p.Name)
}

// GetProviderBenefitMessage returns a message about CargoShip benefits for this provider
func (p *ProviderPricing) GetProviderBenefitMessage() string {
	switch p.Provider {
	case ProviderWasabi:
		return "Wasabi has no monitoring fees, but chunking still reduces object count for better management and faster listing"
	case ProviderBackblazeB2:
		return "Backblaze B2 has no monitoring fees, but chunking reduces request costs and simplifies object management"
	case ProviderMinIO:
		return "MinIO has no cloud costs, but chunking provides organizational benefits (fewer objects to manage, faster operations)"
	default:
		return "CargoShip has no rates for this provider, but chunking still means far fewer objects to manage and list"
	}
}

// ValidateProvider checks if a provider string is valid
func ValidateProvider(provider string) (StorageProvider, error) {
	p := StorageProvider(provider)
	switch p {
	case ProviderAWS, ProviderWasabi, ProviderBackblazeB2, ProviderMinIO, ProviderCustom:
		return p, nil
	default:
		return "", fmt.Errorf("unsupported provider: %s (supported: aws, wasabi, b2, minio, custom)", provider)
	}
}
