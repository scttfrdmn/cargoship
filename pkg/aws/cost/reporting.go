// Package cost provides cost reporting functionality
package cost

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// CostReporter handles cost reporting and analytics
type CostReporter struct {
	config     *config.CostReportingConfig
	pricingMgr *PricingManager
	s3Client   *s3.Client
	logger     *slog.Logger
	costs      []CostRecord
	// carried holds, per project ID, the totals of records the store's FIFO
	// rotation trimmed (#1275), as loaded; the totals below add them to costs.
	carried map[string]CarriedTotals
	mu      sync.RWMutex

	// clock is the reports' clock, time.Now when nil; a test sets it.
	clock func() time.Time
}

// now is the time on cr's clock.
func (cr *CostReporter) now() time.Time {
	if cr.clock == nil {
		return time.Now()
	}
	return cr.clock()
}

// CostRecord represents a single cost record.
//
// Cost is the net cost: after the contract pricing (cost_control.pricing,
// #1391), of the upload's first month, a month of storage and its requests
// (CostEstimate.TotalCost, #2546). CheckProjectBudget enforces budgets on
// it; the CLI's budget gate, CheckWindowBudgets, on the accrual ledger,
// which books the storage by the day it accrues. OriginalCost is the cost at
// list prices, DiscountApplied the savings (OriginalCost less Cost), and
// Discounts the names of the discounts and price overrides applied. A record
// written before contract pricing has DiscountApplied 0, so it reads as list
// = net = Cost (Amount).
type CostRecord struct {
	Timestamp    time.Time `json:"timestamp"`
	Operation    string    `json:"operation"` // "upload", "download", "storage"
	Service      string    `json:"service"`   // "s3", "ec2", etc.
	Region       string    `json:"region"`
	StorageClass string    `json:"storage_class,omitempty"`
	SizeBytes    int64     `json:"size_bytes"`
	SizeGB       float64   `json:"size_gb"`
	// StoredBytes is what S3 stores for the record's data, the size its
	// storage was priced on (#1702; ClassUsage.StoredBytes). 0 is not
	// measured: the storage was priced on SizeBytes. SizeBytes and SizeGB stay
	// the raw size, which the volume quota counts. Omitted when 0, so a record
	// without it, and every record written before it, round-trips unchanged. A
	// release before it that rewrites the record drops the field but keeps the
	// record's Cost, which was priced when the record was written.
	StoredBytes     int64             `json:"stored_bytes,omitempty"`
	Cost            float64           `json:"cost"`
	OriginalCost    float64           `json:"original_cost"`
	DiscountApplied float64           `json:"discount_applied"`
	Discounts       []string          `json:"discounts,omitempty"`
	Currency        string            `json:"currency"`
	FileName        string            `json:"file_name,omitempty"`
	JobID           string            `json:"job_id,omitempty"`
	ProjectID       string            `json:"project_id,omitempty"` // Manifest UploadID (Issue #147 Phase 2)
	Tags            map[string]string `json:"tags,omitempty"`

	// OperationID names the operation the record is part of (#1609): the
	// records of one RecordArchivalCosts call, one per storage class, share
	// it. Records written before it existed have none; see operationGroups.
	OperationID string `json:"operation_id,omitempty"`

	// DVC pipeline provenance (Issue #186)
	DVCStage     string `json:"dvc_stage,omitempty"`
	DVCPipeline  string `json:"dvc_pipeline,omitempty"`
	GitCommit    string `json:"git_commit,omitempty"`
	ExperimentID string `json:"experiment_id,omitempty"`
}

// Amount is r's cost at list prices and net (#1391): net is Cost, the list
// Cost plus the savings. A record from before contract pricing reads as list =
// net = Cost.
func (r CostRecord) Amount() pricelist.Amount {
	return pricelist.NewAmount(r.Cost+r.DiscountApplied, r.Cost)
}

// ListNet is a breakdown of costs at list prices and net, by the same keys as
// the net breakdown beside it (#1391).
type ListNet map[string]pricelist.Amount

// add adds a to key's entry.
func (l ListNet) add(key string, a pricelist.Amount) {
	l[key] = l[key].Plus(a)
}

// DVCStageSummary provides cost summary for a DVC pipeline stage (Issue #186).
type DVCStageSummary struct {
	DVCStage    string             `json:"dvc_stage"`
	TotalCost   float64            `json:"total_cost"`
	TotalSizeGB float64            `json:"total_size_gb"`
	RecordCount int                `json:"record_count"`
	Currency    string             `json:"currency"`
	ByCommit    map[string]float64 `json:"by_commit,omitempty"`
	FirstRun    time.Time          `json:"first_run"`
	LastRun     time.Time          `json:"last_run"`

	// PartialHistory is true when the ledger holds carried-forward totals
	// (#1275): records it trimmed, which keep no DVC stage, so this stage's
	// totals may leave some out (#1291).
	PartialHistory bool `json:"partial_history,omitempty"`
}

// CarriedForwardKey is the breakdown entry that holds a project's
// carried-forward totals (#1275): spend from records the ledger cap trimmed,
// which keep no region, storage class or DVC stage. With it a breakdown adds up
// to the total beside it, and says which part it can't attribute (#1291).
const CarriedForwardKey = "(carried forward)"

// CostSummary provides cost summary statistics
type CostSummary struct {
	Period          string               `json:"period"`
	TotalCost       float64              `json:"total_cost"`
	TotalSavings    float64              `json:"total_savings"`
	Currency        string               `json:"currency"`
	ByService       map[string]float64   `json:"by_service"`
	ByRegion        map[string]float64   `json:"by_region"`
	ByStorageClass  map[string]float64   `json:"by_storage_class"`
	ByOperation     map[string]float64   `json:"by_operation"`
	ByProject       map[string]float64   `json:"by_project,omitempty"` // Project-based cost tracking (Issue #147 Phase 2)
	TopFiles        []CostRecord         `json:"top_files"`
	DailyCosts      map[string]float64   `json:"daily_costs"`
	Trends          CostTrends           `json:"trends"`
	Recommendations []CostRecommendation `json:"recommendations"`

	// PartialHistory is true when the period reaches into records the ledger
	// cap trimmed and carried forward as totals (#1275). Those keep no time,
	// region or class, so this report's totals and breakdowns leave them out
	// (#1291).
	PartialHistory bool `json:"partial_history,omitempty"`

	// TotalCost and the breakdowns above are net of the contract pricing
	// (#1391). Each _list_net gives the same figures at list prices and net,
	// and the savings; TotalSavings is TotalCostListNet.Savings.
	TotalCostListNet      pricelist.Amount `json:"total_cost_list_net"`
	ByServiceListNet      ListNet          `json:"by_service_list_net,omitempty"`
	ByRegionListNet       ListNet          `json:"by_region_list_net,omitempty"`
	ByStorageClassListNet ListNet          `json:"by_storage_class_list_net,omitempty"`
	ByProjectListNet      ListNet          `json:"by_project_list_net,omitempty"`
	// DiscountsApplied names the discounts and price overrides the records
	// were priced with.
	DiscountsApplied []string `json:"discounts_applied,omitempty"`
}

// newListNets makes s's _list_net breakdowns.
func (s *CostSummary) newListNets() {
	s.ByServiceListNet, s.ByRegionListNet, s.ByStorageClassListNet, s.ByProjectListNet = ListNet{}, ListNet{}, ListNet{}, ListNet{}
}

// addListNet adds record c to s's list and net totals and breakdowns.
func (s *CostSummary) addListNet(c CostRecord) {
	a := c.Amount()
	s.TotalCostListNet = s.TotalCostListNet.Plus(a)
	s.ByServiceListNet.add(c.Service, a)
	s.ByRegionListNet.add(c.Region, a)
	if c.StorageClass != "" {
		s.ByStorageClassListNet.add(c.StorageClass, a)
	}
	if c.ProjectID != "" {
		s.ByProjectListNet.add(c.ProjectID, a)
	}
	s.DiscountsApplied = pricelist.MergeNames(s.DiscountsApplied, c.Discounts...)
}

// CostTrends shows cost trends and projections
type CostTrends struct {
	DailyAverage      float64 `json:"daily_average"`
	WeeklyAverage     float64 `json:"weekly_average"`
	MonthlyProjection float64 `json:"monthly_projection"`
	GrowthRate        float64 `json:"growth_rate"`        // Percentage
	SeasonalVariation float64 `json:"seasonal_variation"` // Percentage
	CostPerGB         float64 `json:"cost_per_gb"`
	CostPerOperation  float64 `json:"cost_per_operation"`
}

// CostRecommendation provides cost optimization recommendations
type CostRecommendation struct {
	Type            string  `json:"type"`     // "storage_class", "region", "lifecycle"
	Priority        string  `json:"priority"` // "high", "medium", "low"
	Description     string  `json:"description"`
	PotentialSaving float64 `json:"potential_saving"`
	Implementation  string  `json:"implementation"`
	Impact          string  `json:"impact"`
}

// NewCostReporter creates a new cost reporter
func NewCostReporter(cfg *config.CostReportingConfig, pricingMgr *PricingManager, s3Client *s3.Client, logger *slog.Logger) *CostReporter {
	if logger == nil {
		logger = slog.Default()
	}

	return &CostReporter{
		config:     cfg,
		pricingMgr: pricingMgr,
		s3Client:   s3Client,
		logger:     logger.With("component", "cost-reporter"),
		costs:      make([]CostRecord, 0),
	}
}

// RecordCost records a cost entry
func (cr *CostReporter) RecordCost(record CostRecord) {
	cr.mu.Lock()
	defer cr.mu.Unlock()

	if record.Timestamp.IsZero() {
		record.Timestamp = time.Now()
	}

	if record.Currency == "" {
		record.Currency = "USD"
	}

	// Calculate size in GB if not provided
	if record.SizeGB == 0 && record.SizeBytes > 0 {
		record.SizeGB = float64(record.SizeBytes) / (1024 * 1024 * 1024)
	}

	cr.costs = append(cr.costs, record)

	cr.logger.Debug("Cost recorded",
		"operation", record.Operation,
		"service", record.Service,
		"cost", record.Cost,
		"size_gb", record.SizeGB)
}

// SeedRecords replaces the in-memory cost ledger with the given records. Used
// at startup to rehydrate persisted spend history so GetProjectCosts and the
// other cr.costs readers reflect prior uploads across process restarts (#246).
func (cr *CostReporter) SeedRecords(records []CostRecord) {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	if records == nil {
		cr.costs = make([]CostRecord, 0)
		return
	}
	cr.costs = records
}

// SeedCarried sets the carried-forward totals of the records the store's FIFO
// rotation trimmed (#1275), as loaded with the ledger SeedRecords seeds. The
// project totals, the global totals, a project's first upload, and the windowed
// sums all count them, so a trim never lowers what budget status reports or
// what enforcement compares with a limit.
func (cr *CostReporter) SeedCarried(carried map[string]CarriedTotals) {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	cr.carried = cloneCarried(carried)
}

// carriedOverlapsLocked reports whether the carried-forward totals of projectID,
// or of any project when projectID is "", may hold records from [start, end); a
// zero end leaves the window open (#1291). The caller holds cr.mu.
func (cr *CostReporter) carriedOverlapsLocked(projectID string, start, end time.Time) bool {
	for id, c := range cr.carried {
		if (projectID == "" || id == projectID) && c.overlaps(start, end) {
			return true
		}
	}
	return false
}

// SnapshotRecords returns a copy of the current cost ledger, safe to hand to the
// budget store for persistence without racing concurrent RecordCost calls (#246).
func (cr *CostReporter) SnapshotRecords() []CostRecord {
	cr.mu.RLock()
	defer cr.mu.RUnlock()
	out := make([]CostRecord, len(cr.costs))
	copy(out, cr.costs)
	return out
}

// RecordArchivalCost records cost for an archival operation that stored
// sizeBytes as objects data objects (0 = not known; see EstimateArchivalCost).
// It records no stored size, so its storage is priced on sizeBytes, the raw
// size (#1702); RecordArchivalCosts takes one (ClassUsage.StoredBytes). The
// CLI records through Manager.RecordCompletedUploadByClass. This, the
// one-class form, stays as exported API, and the package's tests record
// through it (#2094 review).
func (cr *CostReporter) RecordArchivalCost(ctx context.Context, fileName string, sizeBytes, objects int64, storageClass config.StorageClass, region string, jobID string, projectID string, tags map[string]string) error {
	return cr.RecordArchivalCosts(ctx, fileName, []ClassUsage{{StorageClass: storageClass, SizeBytes: sizeBytes, Objects: objects}}, region, jobID, projectID, tags)
}

// ClassUsage is what one archival operation stored in one storage class
// (#1497): SizeBytes of data as Objects data objects (0 = not known; see
// EstimateArchivalCost).
//
// SizeBytes is the raw size, the data protected: what the volume quota counts.
// StoredBytes is what S3 stores for it, the size its storage is billed on
// (#1702): a chunked upload's compressed chunk objects, a direct upload's
// files. 0 is not measured, and the record is priced on SizeBytes, which
// overstates the cost of compressible data rather than understating it.
//
// Small is, of its Objects, those under 128 KB, their count and bytes, when
// the caller knows each object's size (#2198): the record and its accrual
// entry then bill each object at the class's minimum, and charge
// INTELLIGENT_TIERING's fee on each of 128 KB or more. nil is not known, and
// the class is priced on its average object size (EstimateArchivalCost).
// Small objects that don't fit the class are dropped, with a warning.
//
// Location is the s3://bucket/prefix the upload stored the class's objects
// under, in UploadLocation's form, which its accrual entry keeps (#1472, the
// #1444 plan's PR 4): a delete there closes the entry (#1473), and reconcile
// lists it (#1477). The legacy record doesn't carry it. "" is not known, as
// for an adopted entry: reconcile then needs --location to find the data,
// and recording it warns, since every CLI record site gives one.
type ClassUsage struct {
	StorageClass config.StorageClass
	SizeBytes    int64
	StoredBytes  int64
	Objects      int64
	Small        *pricingfallback.SmallObjects
	Location     string
	// Resumed is, for a resume's record of the whole upload, what its
	// interrupted runs stored of the class before it, and since when
	// (#2199). nil for any other upload. The class's accrual entry then
	// accrues that much from Resumed.Since (AccrualEntry.Resumed). Recorded
	// from the record's time, the storage between the interruption and the
	// resume was never booked.
	Resumed *ResumedUsage
	// StoredFrom is when the run that records the class first stored data
	// of the upload, or a time before that and after the run started, on
	// the record's clock, this host's (#3011): when the run's budget gate
	// let it through, or when its pipeline started. Recorded from the
	// record's time, the run's own storage until its record was never
	// booked. The class's accrual entry then stores its whole size from
	// StoredFrom, which errs high by what the run stored later, and its
	// minimum storage duration and requests count from the record
	// (AccrualEntry.Resumed). For a resume's record (Resumed), it is when
	// the resume's own run began storing: until then the entry stores what
	// the interrupted runs stored, from Resumed.Since. Zero is not known,
	// and the class is recorded from the record's time, as before #3011;
	// so is one at or after it, as a clock that has gone back can give.
	StoredFrom time.Time
}

// ResumedUsage is what a resumed upload's interrupted runs stored of a class
// before the resume (#2199), for ClassUsage.Resumed.
type ResumedUsage struct {
	// Since is when the upload's first run started
	// (resume.UploadState.StartTime): the earliest any of it was stored. A
	// zero Since, or one not before the record, records the class as an
	// upload is recorded, from the record's time.
	Since time.Time
	// Bytes is what they stored, on the class's priced basis: what S3 stores
	// of it when the record measures that (ClassUsage.StoredBytes), else the
	// raw bytes (resume.UploadState.CompletedBytes, for a direct upload).
	// The entry books no more than its own size from Since: its stored
	// bytes, when measured, or its raw bytes. A class an --auto-tier upload
	// stored only part of them in may be given them all, which errs high.
	Bytes int64
	// Objects is the data objects they stored, 0 when not known: the
	// class's every object is then counted from Since, which errs high.
	Objects int64
}

// RecordArchivalCosts records an archival operation that stored data in one
// or more storage classes, as one record per class priced at that class's rate
// (#1497: an --auto-tier upload's objects are in several). Every class is
// priced before any is recorded, so an estimate failure records nothing. The
// records are a nanosecond apart, so the budget store, which tells records
// apart by job, name and time (recordKey), keeps each one. They share an
// operation ID (#1609), so they count as one operation.
func (cr *CostReporter) RecordArchivalCosts(ctx context.Context, fileName string, usage []ClassUsage, region string, jobID string, projectID string, tags map[string]string) error {
	_, err := cr.recordArchivalCosts(ctx, fileName, usage, region, jobID, projectID, tags)
	return err
}

// pricedRecord is a record RecordArchivalCosts recorded, with the estimate
// it was priced from and the location its usage gave, which its accrual
// entry is made from (#1472).
type pricedRecord struct {
	record     CostRecord
	estimate   *CostEstimate
	location   string
	resumed    *ResumedUsage // #2199
	storedFrom time.Time     // #3011
}

// recordArchivalCosts is RecordArchivalCosts, returning what it recorded.
func (cr *CostReporter) recordArchivalCosts(ctx context.Context, fileName string, usage []ClassUsage, region string, jobID string, projectID string, tags map[string]string) ([]pricedRecord, error) {
	if len(usage) == 0 {
		return nil, fmt.Errorf("no storage class to record for %s", fileName)
	}
	now := time.Now()
	opID := newOperationID()
	records := make([]pricedRecord, 0, len(usage))
	for i, u := range usage {
		record, estimate, err := cr.archivalRecord(ctx, now.Add(time.Duration(i)), fileName, u, region, jobID, projectID, tags)
		if err != nil {
			return nil, err
		}
		record.OperationID = opID
		records = append(records, pricedRecord{record: record, estimate: estimate, location: u.Location, resumed: u.Resumed,
			storedFrom: u.StoredFrom})
	}
	for _, r := range records {
		cr.RecordCost(r.record) // keeps its identity: it has a time
	}
	return records, nil
}

// archivalRecord prices u and returns its record, timestamped at, and the
// estimate it priced it from.
func (cr *CostReporter) archivalRecord(ctx context.Context, at time.Time, fileName string, u ClassUsage, region, jobID, projectID string, tags map[string]string) (CostRecord, *CostEstimate, error) {
	sizeGB := float64(u.SizeBytes) / (1024 * 1024 * 1024)

	// #1702: priced on what S3 stores, when that is measured; the raw size
	// otherwise. The record's size stays raw, for the volume quota.
	pricedGB := sizeGB
	if u.StoredBytes > 0 {
		pricedGB = float64(u.StoredBytes) / (1024 * 1024 * 1024)
	}
	// #2198: per object, where the caller knows which are under 128 KB.
	small := u.Small
	if small != nil {
		pricedBytes := u.SizeBytes
		if u.StoredBytes > 0 {
			pricedBytes = u.StoredBytes
		}
		if err := small.Validate(u.Objects, pricedBytes); err != nil {
			cr.logger.Warn("budget store: an upload's small objects don't fit it; it is priced on its average object size",
				"job_id", jobID, "storage_class", u.StorageClass, "error", err)
			small = nil
		}
	}
	estimate, err := cr.pricingMgr.estimateArchival(ctx, pricedGB, u.Objects, small, u.StorageClass, region)
	if err != nil {
		return CostRecord{}, nil, fmt.Errorf("failed to estimate archival cost: %w", err)
	}

	// Record the cost
	record := CostRecord{
		Timestamp:       at,
		Operation:       "upload",
		Service:         "s3",
		Region:          region,
		StorageClass:    string(u.StorageClass),
		SizeBytes:       u.SizeBytes,
		SizeGB:          sizeGB,
		StoredBytes:     u.StoredBytes,
		Cost:            estimate.TotalCost, // net: what budgets enforce (#1391)
		OriginalCost:    estimate.TotalCostListNet.ListCost,
		DiscountApplied: estimate.TotalCostListNet.Savings,
		Discounts:       estimate.DiscountsApplied,
		Currency:        estimate.Currency,
		FileName:        filepath.Base(fileName),
		JobID:           jobID,
		ProjectID:       projectID,
		Tags:            tags,
	}

	// Extract DVC provenance fields from tags (Issue #186)
	if tags != nil {
		record.DVCStage = tags["dvc_stage"]
		record.DVCPipeline = tags["dvc_pipeline"]
		record.GitCommit = tags["git_commit"]
		record.ExperimentID = tags["experiment_id"]
	}
	return record, estimate, nil
}

// GenerateReport generates a cost report for the specified period
func (cr *CostReporter) GenerateReport(ctx context.Context, period string) (*CostSummary, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	// Filter costs by period
	startTime, endTime, err := cr.parsePeriod(period)
	if err != nil {
		return nil, fmt.Errorf("invalid period: %w", err)
	}

	filteredCosts := cr.filterCostsByPeriod(startTime, endTime)
	partial := cr.carriedOverlapsLocked("", startTime, endTime)
	if len(filteredCosts) == 0 {
		return &CostSummary{
			Period:         period,
			Currency:       "USD",
			ByService:      make(map[string]float64),
			ByRegion:       make(map[string]float64),
			ByStorageClass: make(map[string]float64),
			ByOperation:    make(map[string]float64),
			DailyCosts:     make(map[string]float64),
			PartialHistory: partial,
		}, nil
	}

	summary := &CostSummary{
		Period:         period,
		Currency:       filteredCosts[0].Currency,
		ByService:      make(map[string]float64),
		ByRegion:       make(map[string]float64),
		ByStorageClass: make(map[string]float64),
		ByOperation:    make(map[string]float64),
		ByProject:      make(map[string]float64),
		DailyCosts:     make(map[string]float64),
		PartialHistory: partial,
	}
	summary.newListNets()

	// Calculate totals and breakdowns
	for _, cost := range filteredCosts {
		summary.TotalCost += cost.Cost
		summary.TotalSavings += cost.DiscountApplied
		summary.addListNet(cost)

		summary.ByService[cost.Service] += cost.Cost
		summary.ByRegion[cost.Region] += cost.Cost
		if cost.StorageClass != "" {
			summary.ByStorageClass[cost.StorageClass] += cost.Cost
		}
		summary.ByOperation[cost.Operation] += cost.Cost
		if cost.ProjectID != "" {
			summary.ByProject[cost.ProjectID] += cost.Cost
		}

		// Daily breakdown, by the window's dates.
		summary.DailyCosts[reportDay(cost.Timestamp, startTime.Location())] += cost.Cost
	}

	// Get top cost files
	summary.TopFiles = cr.getTopCostFiles(filteredCosts, 10)

	// Calculate trends
	summary.Trends = cr.calculateTrends(filteredCosts, startTime, endTime)

	// Generate recommendations
	summary.Recommendations = cr.generateRecommendations(filteredCosts)

	return summary, nil
}

// ExportReport exports a cost report in the specified format
func (cr *CostReporter) ExportReport(ctx context.Context, summary *CostSummary, format string, outputPath string) error {
	switch strings.ToLower(format) {
	case "json":
		return cr.exportJSON(summary, outputPath)
	case "csv":
		return cr.exportCSV(summary, outputPath)
	default:
		return fmt.Errorf("unsupported export format: %s", format)
	}
}

// UploadReportToS3 uploads a report to S3
func (cr *CostReporter) UploadReportToS3(ctx context.Context, reportPath string, bucket string, key string) error {
	if cr.s3Client == nil {
		return fmt.Errorf("S3 client not configured")
	}

	file, err := os.Open(reportPath)
	if err != nil {
		return fmt.Errorf("failed to open report file: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			cr.logger.Warn("Failed to close report file", "error", err)
		}
	}()

	_, err = cr.s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Body:   file,
		Metadata: map[string]string{
			"generated-by": "cargoship-cost-reporter",
			"generated-at": time.Now().Format(time.RFC3339),
		},
	})

	if err != nil {
		return fmt.Errorf("failed to upload report to S3: %w", err)
	}

	cr.logger.Info("Cost report uploaded to S3", "bucket", bucket, "key", key)
	return nil
}

// ValidateReportPeriod returns the error a report for period would fail with,
// or nil when period is one the reports accept: today, yesterday, week,
// this_week, month, this_month, last_month, or YYYY-MM-DD_to_YYYY-MM-DD. It
// lets a command refuse a bad --period before it loads anything (#1463).
func ValidateReportPeriod(period string) error {
	_, _, err := new(CostReporter).parsePeriod(period)
	return err
}

// Helper methods

// parsePeriod returns the window [start, end) a report for period covers:
// whole calendar days on cr's clock, from midnight to midnight in its time
// zone (#1528). A day is a date, not 24 hours: across a DST change it is 23
// or 25 hours long, and a custom range's dates are the clock's, not UTC's.
func (cr *CostReporter) parsePeriod(period string) (time.Time, time.Time, error) {
	now := cr.now()
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)

	switch strings.ToLower(period) {
	case "today":
		return today, today.AddDate(0, 0, 1), nil

	case "yesterday":
		start := today.AddDate(0, 0, -1)
		return start, today, nil

	case "week", "this_week":
		// From Sunday at 00:00 local time.
		start := today.AddDate(0, 0, -int(now.Weekday()))
		return start, start.AddDate(0, 0, 7), nil

	case "month", "this_month":
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
		return start, start.AddDate(0, 1, 0), nil

	case "last_month":
		start := time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, loc)
		return start, start.AddDate(0, 1, 0), nil

	default:
		// A custom range of dates, both included.
		parts := strings.Split(period, "_to_")
		if len(parts) == 2 {
			start, err := time.ParseInLocation("2006-01-02", parts[0], loc)
			if err != nil {
				return time.Time{}, time.Time{}, fmt.Errorf("invalid start date: %w", err)
			}
			end, err := time.ParseInLocation("2006-01-02", parts[1], loc)
			if err != nil {
				return time.Time{}, time.Time{}, fmt.Errorf("invalid end date: %w", err)
			}
			return start, end.AddDate(0, 0, 1), nil
		}

		return time.Time{}, time.Time{}, fmt.Errorf("unsupported period: %s", period)
	}
}

// reportDay is the date t falls on in loc, a report window's time zone: the
// key of a daily breakdown. A record keeps the zone it was written in (a fleet
// agent's may be UTC), so its own date can be the next or the previous one.
func reportDay(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02")
}

// calendarDays is how many dates the window [start, end) spans, end's date
// not included: a window from parsePeriod runs midnight to midnight, and is a
// whole number of days however many hours a DST change makes it.
func calendarDays(start, end time.Time) int {
	sy, sm, sd := start.Date()
	ey, em, ed := end.In(start.Location()).Date()
	from := time.Date(sy, sm, sd, 0, 0, 0, 0, time.UTC)
	to := time.Date(ey, em, ed, 0, 0, 0, 0, time.UTC)
	return int(to.Sub(from).Hours() / 24)
}

func (cr *CostReporter) filterCostsByPeriod(start, end time.Time) []CostRecord {
	var filtered []CostRecord

	for _, cost := range cr.costs {
		// Use inclusive start bound and exclusive end bound: [start, end)
		if (cost.Timestamp.After(start) || cost.Timestamp.Equal(start)) && cost.Timestamp.Before(end) {
			filtered = append(filtered, cost)
		}
	}

	return filtered
}

func (cr *CostReporter) getTopCostFiles(costs []CostRecord, limit int) []CostRecord {
	// Sort by cost descending
	sort.Slice(costs, func(i, j int) bool {
		return costs[i].Cost > costs[j].Cost
	})

	if len(costs) > limit {
		return costs[:limit]
	}

	return costs
}

func (cr *CostReporter) calculateTrends(costs []CostRecord, start, end time.Time) CostTrends {
	if len(costs) == 0 {
		return CostTrends{}
	}

	totalCost := 0.0
	totalSize := 0.0
	totalOps := float64(countOperations(costs)) // #1609: not one per class

	dailyCosts := make(map[string]float64)

	for _, cost := range costs {
		totalCost += cost.Cost
		totalSize += cost.SizeGB

		dailyCosts[reportDay(cost.Timestamp, start.Location())] += cost.Cost
	}

	// Calendar days, not 24-hour ones (#1528).
	days := float64(calendarDays(start, end))
	if days < 1 {
		days = 1
	}

	trends := CostTrends{
		DailyAverage:      totalCost / days,
		WeeklyAverage:     totalCost / days * 7,
		MonthlyProjection: totalCost / days * 30,
	}
	// #1608: each ratio only over a denominator above 0. A period whose
	// records stored no bytes (a direct upload of empty files records request
	// cost with 0 bytes) made CostPerGB +Inf, and `cost report --json` failed.
	if totalSize > 0 {
		trends.CostPerGB = totalCost / totalSize
	}
	if totalOps > 0 {
		trends.CostPerOperation = totalCost / totalOps
	}

	// Growth from the first half of the days to the second (simplified), in
	// date order (#1608): it split them in Go's randomized map order, so the
	// same data gave a different rate from one run to the next. The keys are
	// reportDay's YYYY-MM-DD, so they sort as dates.
	if len(dailyCosts) > 1 {
		dates := slices.Sorted(maps.Keys(dailyCosts))
		values := make([]float64, 0, len(dates))
		for _, d := range dates {
			values = append(values, dailyCosts[d])
		}

		firstAvg := average(values[:len(values)/2])
		secondAvg := average(values[len(values)/2:])
		if firstAvg > 0 {
			trends.GrowthRate = ((secondAvg - firstAvg) / firstAvg) * 100
		}
	}

	return finiteTrends(trends)
}

// finiteTrends returns t with each field that is NaN or ±Inf as 0, so a
// report always encodes as JSON (#1608). A non-finite cost in a record, or a
// sum that overflows, would make one so.
func finiteTrends(t CostTrends) CostTrends {
	for _, f := range []*float64{&t.DailyAverage, &t.WeeklyAverage, &t.MonthlyProjection,
		&t.GrowthRate, &t.SeasonalVariation, &t.CostPerGB, &t.CostPerOperation} {
		*f = finite(*f)
	}
	return t
}

func (cr *CostReporter) generateRecommendations(costs []CostRecord) []CostRecommendation {
	var recommendations []CostRecommendation

	// Analyze storage class usage
	storageClassCosts := make(map[string]float64)
	storageClassSizes := make(map[string]float64)

	for _, cost := range costs {
		if cost.StorageClass != "" {
			storageClassCosts[cost.StorageClass] += cost.Cost
			storageClassSizes[cost.StorageClass] += cost.SizeGB
		}
	}

	// Recommend moving to cheaper storage classes
	standardCost := storageClassCosts["STANDARD"]
	standardSize := storageClassSizes["STANDARD"]

	if standardCost > 0 && standardSize > 0 {
		// Suggest moving to Intelligent Tiering
		potentialSaving := standardCost * 0.2 // Assume 20% savings
		if potentialSaving > 10 {             // Only recommend if savings > $10
			recommendations = append(recommendations, CostRecommendation{
				Type:            "storage_class",
				Priority:        "medium",
				Description:     "Consider moving infrequently accessed data from Standard to Intelligent Tiering",
				PotentialSaving: potentialSaving,
				Implementation:  "Configure lifecycle policies to automatically transition objects",
				Impact:          "No performance impact, automatic cost optimization",
			})
		}
	}

	// Recommend archive for old data
	if standardSize > 100 { // > 100GB
		archiveSaving := standardCost * 0.8 // Assume 80% savings for archive
		recommendations = append(recommendations, CostRecommendation{
			Type:            "lifecycle",
			Priority:        "high",
			Description:     "Archive data older than 90 days to Glacier or Deep Archive",
			PotentialSaving: archiveSaving,
			Implementation:  "Set up S3 lifecycle rules for automatic archiving",
			Impact:          "Longer retrieval times for archived data",
		})
	}

	return recommendations
}

func (cr *CostReporter) exportJSON(summary *CostSummary, outputPath string) error {
	file, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := file.Close(); err != nil {
			// Error closing file during export - not critical
			_ = err
		}
	}()

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	return encoder.Encode(summary)
}

func (cr *CostReporter) exportCSV(summary *CostSummary, outputPath string) error {
	file, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := file.Close(); err != nil {
			// Error closing file during export - not critical
			_ = err
		}
	}()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	// Write header
	headers := []string{"Date", "Service", "Region", "Operation", "Cost", "Currency"}
	if err := writer.Write(headers); err != nil {
		return err
	}

	// Write daily costs
	for date, cost := range summary.DailyCosts {
		record := []string{
			date,
			"s3", // Simplified for now
			"",   // Region would need to be tracked separately
			"",   // Operation would need to be tracked separately
			fmt.Sprintf("%.4f", cost),
			summary.Currency,
		}
		if err := writer.Write(record); err != nil {
			return err
		}
	}

	return nil
}

// sameOperationWithin is how close in time the records of one operation are,
// for records written before operation IDs: RecordArchivalCosts recorded an
// upload whose objects are in several storage classes as one record per
// class, a nanosecond apart (#1497).
const sameOperationWithin = time.Microsecond

// newOperationID returns a random operation ID (#1609). It reads crypto/rand,
// as the repo's SAST policy asks; if that fails it falls back to the clock,
// which only risks two operations in one clock tick counting as one.
func newOperationID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// operationGroups assigns each of records the operation it is part of
// (#1609): group[i] == group[j] when records i and j are records of one
// operation. Every count of operations and the ledger trim's cut use it, so
// they agree.
//
// A record with an operation ID is in that ID's operation. One without an ID
// and with no job ID is an operation of its own. One without an ID and with a
// job ID was written before IDs existed: it is in one operation with the
// records of the same operation, job and name timestamped within
// sameOperationWithin of the one before it in time, as RecordArchivalCosts
// wrote an upload's records per class. The grouping doesn't depend on the
// order of records.
func operationGroups(records []CostRecord) []int {
	group := make([]int, len(records))
	next := 0
	byID := map[string]int{}
	type legacyKey struct{ op, job, name string }
	legacy := map[legacyKey][]int{}
	var legacyKeys []legacyKey
	for i, r := range records {
		switch {
		case r.OperationID != "":
			g, ok := byID[r.OperationID]
			if !ok {
				g = next
				next++
				byID[r.OperationID] = g
			}
			group[i] = g
		case r.JobID == "":
			group[i] = next
			next++
		default:
			k := legacyKey{r.Operation, r.JobID, r.FileName}
			if _, ok := legacy[k]; !ok {
				legacyKeys = append(legacyKeys, k)
			}
			legacy[k] = append(legacy[k], i)
		}
	}
	for _, k := range legacyKeys {
		idx := legacy[k]
		sort.SliceStable(idx, func(a, b int) bool { return records[idx[a]].Timestamp.Before(records[idx[b]].Timestamp) })
		for j, i := range idx {
			if j == 0 || records[i].Timestamp.Sub(records[idx[j-1]].Timestamp) >= sameOperationWithin {
				next++
			}
			group[i] = next - 1
		}
	}
	return group
}

// countOperations is how many operations records hold (#1609), grouped as
// operationGroups groups them. The records of one upload in several storage
// classes (#1497) are one operation; each was counted as a file of its own
// (`cost project`'s Total Files, a compliance report's) and as an operation of
// its own (cost_per_operation).
func countOperations(records []CostRecord) int {
	distinct := map[int]bool{}
	for _, g := range operationGroups(records) {
		distinct[g] = true
	}
	return len(distinct)
}

// Utility functions
func average(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}

	sum := 0.0
	for _, v := range values {
		sum += v
	}

	return sum / float64(len(values))
}

// GetCurrentMonthCosts returns costs for the current month
func (cr *CostReporter) GetCurrentMonthCosts() float64 {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())

	totalCost := 0.0
	for _, cost := range cr.costs {
		if cost.Timestamp.After(monthStart) {
			totalCost += cost.Cost
		}
	}
	for _, c := range cr.carried {
		if c.overlaps(monthStart, time.Time{}) {
			totalCost += c.Cost
		}
	}

	return totalCost
}

// GetCurrentMonthAmount is GetCurrentMonthCosts at list prices and net
// (#1391): its NetCost is GetCurrentMonthCosts.
func (cr *CostReporter) GetCurrentMonthAmount() pricelist.Amount {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())

	var total pricelist.Amount
	for _, cost := range cr.costs {
		if cost.Timestamp.After(monthStart) {
			total = total.Plus(cost.Amount())
		}
	}
	for _, c := range cr.carried {
		if c.overlaps(monthStart, time.Time{}) {
			total = total.Plus(c.Amount())
		}
	}
	return total
}

// Project-based cost tracking methods (Issue #147 Phase 2)

// ListProjects returns all unique project IDs that have cost records, including
// those whose records were all trimmed into carried totals (#1275).
func (cr *CostReporter) ListProjects() []string {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	projectSet := make(map[string]bool)
	for _, cost := range cr.costs {
		if cost.ProjectID != "" {
			projectSet[cost.ProjectID] = true
		}
	}
	for id, c := range cr.carried {
		if id != "" && c.Records > 0 {
			projectSet[id] = true
		}
	}

	projects := make([]string, 0, len(projectSet))
	for project := range projectSet {
		projects = append(projects, project)
	}

	// Sort alphabetically for consistent ordering
	sort.Strings(projects)
	return projects
}

// GetProjectCosts returns total costs for a specific project, carried-forward
// totals included (#1275).
func (cr *CostReporter) GetProjectCosts(projectID string) float64 {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	totalCost := cr.carried[projectID].Cost
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID {
			totalCost += cost.Cost
		}
	}

	return totalCost
}

// GetProjectAmount is GetProjectCosts at list prices and net (#1391): its
// NetCost is GetProjectCosts, what the project's budget is enforced on.
func (cr *CostReporter) GetProjectAmount(projectID string) pricelist.Amount {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	total := cr.carried[projectID].Amount()
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID {
			total = total.Plus(cost.Amount())
		}
	}
	return total
}

// GetProjectVolume returns total volume in GB for a specific project,
// carried-forward totals included (#1275).
func (cr *CostReporter) GetProjectVolume(projectID string) float64 {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	totalVolume := cr.carried[projectID].SizeGB
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID {
			totalVolume += cost.SizeGB
		}
	}

	return totalVolume
}

// TotalCosts returns the cost recorded across every project and the records
// with none, carried-forward totals included (#1275): the global ceiling's basis.
func (cr *CostReporter) TotalCosts() float64 {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	total := 0.0
	for _, c := range cr.carried {
		total += c.Cost
	}
	for _, cost := range cr.costs {
		total += cost.Cost
	}
	return total
}

// TotalAmount is TotalCosts at list prices and net (#1391): its NetCost is
// TotalCosts, what the global ceiling is enforced on.
func (cr *CostReporter) TotalAmount() pricelist.Amount {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	var total pricelist.Amount
	for _, c := range cr.carried {
		total = total.Plus(c.Amount())
	}
	for _, cost := range cr.costs {
		total = total.Plus(cost.Amount())
	}
	return total
}

// TotalVolumeGB returns the volume recorded across every project and the
// records with none, carried-forward totals included (#1275).
func (cr *CostReporter) TotalVolumeGB() float64 {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	total := 0.0
	for _, c := range cr.carried {
		total += c.SizeGB
	}
	for _, cost := range cr.costs {
		total += cost.SizeGB
	}
	return total
}

// GetCurrentPeriodVolume returns total volume in GB for the current period.
// Carried-forward totals that overlap the period count whole (#1275).
func (cr *CostReporter) GetCurrentPeriodVolume(start, end time.Time) float64 {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	totalVolume := 0.0
	for _, cost := range cr.costs {
		if (cost.Timestamp.After(start) || cost.Timestamp.Equal(start)) && cost.Timestamp.Before(end) {
			totalVolume += cost.SizeGB
		}
	}
	for _, c := range cr.carried {
		if c.overlaps(start, end) {
			totalVolume += c.SizeGB
		}
	}

	return totalVolume
}

// GetProjectCostsByPeriod returns costs for a specific project within a period
func (cr *CostReporter) GetProjectCostsByPeriod(projectID string, period string) (float64, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	startTime, endTime, err := cr.parsePeriod(period)
	if err != nil {
		return 0, fmt.Errorf("invalid period: %w", err)
	}

	totalCost := 0.0
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID && (cost.Timestamp.After(startTime) || cost.Timestamp.Equal(startTime)) && cost.Timestamp.Before(endTime) {
			totalCost += cost.Cost
		}
	}
	if c := cr.carried[projectID]; c.overlaps(startTime, endTime) {
		totalCost += c.Cost
	}

	return totalCost, nil
}

// GetProjectAmountByPeriod is GetProjectCostsByPeriod at list prices and net
// (#1391): its NetCost is GetProjectCostsByPeriod.
func (cr *CostReporter) GetProjectAmountByPeriod(projectID string, period string) (pricelist.Amount, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	startTime, endTime, err := cr.parsePeriod(period)
	if err != nil {
		return pricelist.Amount{}, fmt.Errorf("invalid period: %w", err)
	}

	var total pricelist.Amount
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID && !cost.Timestamp.Before(startTime) && cost.Timestamp.Before(endTime) {
			total = total.Plus(cost.Amount())
		}
	}
	if c := cr.carried[projectID]; c.overlaps(startTime, endTime) {
		total = total.Plus(c.Amount())
	}
	return total, nil
}

// ProjectSummary provides detailed summary for a single project
type ProjectSummary struct {
	ProjectID        string             `json:"project_id"`
	TotalCost        float64            `json:"total_cost"`
	TotalSavings     float64            `json:"total_savings"`
	TotalFiles       int                `json:"total_files"`
	TotalSizeGB      float64            `json:"total_size_gb"`
	Currency         string             `json:"currency"`
	FirstUpload      time.Time          `json:"first_upload"`
	LastUpload       time.Time          `json:"last_upload"`
	ByRegion         map[string]float64 `json:"by_region"`
	ByStorageClass   map[string]float64 `json:"by_storage_class"`
	AverageCostPerGB float64            `json:"average_cost_per_gb"`

	// TotalCost and the breakdowns above are net of the contract pricing
	// (#1391); each _list_net is the same at list prices and net, and the
	// savings. TotalSavings is TotalCostListNet.Savings.
	TotalCostListNet      pricelist.Amount `json:"total_cost_list_net"`
	ByRegionListNet       ListNet          `json:"by_region_list_net"`
	ByStorageClassListNet ListNet          `json:"by_storage_class_list_net"`
	// DiscountsApplied names the discounts and price overrides the project's
	// records were priced with.
	DiscountsApplied []string `json:"discounts_applied,omitempty"`
}

// GetProjectSummary returns detailed summary for a specific project. Its totals
// and upload times include the project's carried-forward totals (#1275). Those
// keep no region or storage class, so the breakdowns show them as one
// CarriedForwardKey entry (#1291).
func (cr *CostReporter) GetProjectSummary(projectID string) (*ProjectSummary, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	var projectCosts []CostRecord
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID {
			projectCosts = append(projectCosts, cost)
		}
	}
	carried := cr.carried[projectID]

	if len(projectCosts) == 0 && carried.Records == 0 {
		return nil, fmt.Errorf("no cost records found for project: %s", projectID)
	}

	summary := &ProjectSummary{
		ProjectID:             projectID,
		Currency:              "USD",
		ByRegion:              make(map[string]float64),
		ByStorageClass:        make(map[string]float64),
		TotalCost:             carried.Cost,
		TotalSavings:          carried.DiscountApplied,
		TotalFiles:            carried.operations(), // #1609: operations, not records
		FirstUpload:           carried.First,
		LastUpload:            carried.Last,
		TotalCostListNet:      carried.Amount(),
		ByRegionListNet:       ListNet{},
		ByStorageClassListNet: ListNet{},
		DiscountsApplied:      pricelist.MergeNames(nil, carried.Discounts...),
	}
	if len(projectCosts) > 0 {
		summary.Currency = projectCosts[0].Currency
		if carried.Records == 0 {
			summary.FirstUpload = projectCosts[0].Timestamp
			summary.LastUpload = projectCosts[0].Timestamp
		}
	}

	totalSize := carried.SizeGB
	summary.TotalFiles += countOperations(projectCosts) // #1609: an upload, not a record per class

	for _, cost := range projectCosts {
		summary.TotalCost += cost.Cost
		summary.TotalSavings += cost.DiscountApplied
		totalSize += cost.SizeGB

		summary.ByRegion[cost.Region] += cost.Cost
		if cost.StorageClass != "" {
			summary.ByStorageClass[cost.StorageClass] += cost.Cost
		}
		a := cost.Amount()
		summary.TotalCostListNet = summary.TotalCostListNet.Plus(a)
		summary.ByRegionListNet.add(cost.Region, a)
		if cost.StorageClass != "" {
			summary.ByStorageClassListNet.add(cost.StorageClass, a)
		}
		summary.DiscountsApplied = pricelist.MergeNames(summary.DiscountsApplied, cost.Discounts...)

		// Track first and last upload times
		if cost.Timestamp.Before(summary.FirstUpload) {
			summary.FirstUpload = cost.Timestamp
		}
		if cost.Timestamp.After(summary.LastUpload) {
			summary.LastUpload = cost.Timestamp
		}
	}

	// The carried totals keep no region or class: they get their own entry,
	// so each breakdown adds up to TotalCost (#1291).
	if carried.Records > 0 {
		summary.ByRegion[CarriedForwardKey] += carried.Cost
		summary.ByStorageClass[CarriedForwardKey] += carried.Cost
		summary.ByRegionListNet.add(CarriedForwardKey, carried.Amount())
		summary.ByStorageClassListNet.add(CarriedForwardKey, carried.Amount())
	}

	summary.TotalSizeGB = totalSize
	if totalSize > 0 {
		summary.AverageCostPerGB = summary.TotalCost / totalSize
	}

	return summary, nil
}

// GenerateProjectReport generates a cost report filtered by project
func (cr *CostReporter) GenerateProjectReport(ctx context.Context, projectID string, period string) (*CostSummary, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	// Filter costs by period
	startTime, endTime, err := cr.parsePeriod(period)
	if err != nil {
		return nil, fmt.Errorf("invalid period: %w", err)
	}

	// Filter by both project and period
	var filteredCosts []CostRecord
	for _, cost := range cr.costs {
		if cost.ProjectID == projectID && (cost.Timestamp.After(startTime) || cost.Timestamp.Equal(startTime)) && cost.Timestamp.Before(endTime) {
			filteredCosts = append(filteredCosts, cost)
		}
	}

	partial := cr.carried[projectID].overlaps(startTime, endTime)
	if len(filteredCosts) == 0 {
		return &CostSummary{
			Period:         period,
			Currency:       "USD",
			ByService:      make(map[string]float64),
			ByRegion:       make(map[string]float64),
			ByStorageClass: make(map[string]float64),
			ByOperation:    make(map[string]float64),
			ByProject:      make(map[string]float64),
			DailyCosts:     make(map[string]float64),
			PartialHistory: partial,
		}, nil
	}

	summary := &CostSummary{
		Period:         period,
		Currency:       filteredCosts[0].Currency,
		ByService:      make(map[string]float64),
		ByRegion:       make(map[string]float64),
		ByStorageClass: make(map[string]float64),
		ByOperation:    make(map[string]float64),
		ByProject:      map[string]float64{projectID: 0},
		DailyCosts:     make(map[string]float64),
		PartialHistory: partial,
	}
	summary.newListNets()

	// Calculate totals and breakdowns
	for _, cost := range filteredCosts {
		summary.TotalCost += cost.Cost
		summary.TotalSavings += cost.DiscountApplied
		summary.addListNet(cost)

		summary.ByService[cost.Service] += cost.Cost
		summary.ByRegion[cost.Region] += cost.Cost
		if cost.StorageClass != "" {
			summary.ByStorageClass[cost.StorageClass] += cost.Cost
		}
		summary.ByOperation[cost.Operation] += cost.Cost
		summary.ByProject[projectID] += cost.Cost

		// Daily breakdown, by the window's dates.
		summary.DailyCosts[reportDay(cost.Timestamp, startTime.Location())] += cost.Cost
	}

	// Get top cost files
	summary.TopFiles = cr.getTopCostFiles(filteredCosts, 10)

	// Calculate trends
	summary.Trends = cr.calculateTrends(filteredCosts, startTime, endTime)

	// Generate recommendations
	summary.Recommendations = cr.generateRecommendations(filteredCosts)

	return summary, nil
}

// DVC pipeline cost query methods (Issue #186)

// QueryCostsByDVCStage returns an aggregated cost summary for a named DVC pipeline stage.
// Returns an error when no matching records exist.
func (cr *CostReporter) QueryCostsByDVCStage(stage string) (*DVCStageSummary, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	var stageCosts []CostRecord
	for _, c := range cr.costs {
		if c.DVCStage == stage {
			stageCosts = append(stageCosts, c)
		}
	}

	if len(stageCosts) == 0 {
		return nil, fmt.Errorf("no cost records found for DVC stage: %s", stage)
	}

	summary := &DVCStageSummary{
		DVCStage:       stage,
		Currency:       stageCosts[0].Currency,
		ByCommit:       make(map[string]float64),
		FirstRun:       stageCosts[0].Timestamp,
		LastRun:        stageCosts[0].Timestamp,
		PartialHistory: cr.carriedOverlapsLocked("", time.Time{}, time.Time{}),
	}

	for _, c := range stageCosts {
		summary.TotalCost += c.Cost
		summary.TotalSizeGB += c.SizeGB
		summary.RecordCount++

		if c.GitCommit != "" {
			summary.ByCommit[c.GitCommit] += c.Cost
		}
		if c.Timestamp.Before(summary.FirstRun) {
			summary.FirstRun = c.Timestamp
		}
		if c.Timestamp.After(summary.LastRun) {
			summary.LastRun = c.Timestamp
		}
	}

	if len(summary.ByCommit) == 0 {
		summary.ByCommit = nil
	}

	return summary, nil
}

// QueryCostsByGitCommit returns all cost records tagged with the given git commit SHA.
// Returns an error when no matching records exist.
func (cr *CostReporter) QueryCostsByGitCommit(commit string) ([]CostRecord, error) {
	cr.mu.RLock()
	defer cr.mu.RUnlock()

	var records []CostRecord
	for _, c := range cr.costs {
		if c.GitCommit == commit {
			records = append(records, c)
		}
	}

	if len(records) == 0 {
		return nil, fmt.Errorf("no cost records found for git commit: %s", commit)
	}

	return records, nil
}
