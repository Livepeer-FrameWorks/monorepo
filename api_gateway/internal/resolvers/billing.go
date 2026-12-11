package resolvers

import (
	"context"
	"fmt"
	sharedmw "github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/demo"
	gatewayerrors "frameworks/api_gateway/internal/errors"
	"frameworks/api_gateway/internal/middleware"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	periscope "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/periscope"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/pagination"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	x402 "github.com/Livepeer-FrameWorks/monorepo/pkg/x402"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ============================================================================
// CONNECTION RESOLVERS (Relay-style pagination)
// ============================================================================

func requireBillingScope(ctx context.Context, scope string) error {
	authType := ctxkeys.GetAuthType(ctx)
	if scope == "billing:write" {
		// Preserve each mutation's typed unauthenticated result; once a tenant
		// identity exists, the owner/admin policy runs before any backend call.
		if strings.TrimSpace(ctxkeys.GetTenantID(ctx)) == "" && authType != "service" {
			return nil
		}
		return middleware.RequireTenantAction(ctx, scope, authz.ActionManageBilling, ctxkeys.GetTenantID(ctx))
	}
	if authType != "api_token" {
		return nil
	}
	return middleware.RequirePermission(ctx, scope)
}

// DoGetInvoicesConnection returns a Relay-style connection for invoices
func (r *Resolver) DoGetInvoicesConnection(ctx context.Context, first *int, after *string, last *int, before *string) (*model.InvoicesConnection, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic invoices connection")
		invoices := demo.GenerateInvoices()
		return r.buildInvoicesConnection(invoices, first, after), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" && !middleware.IsDemoMode(ctx) {
		return nil, middleware.ErrTenantContextRequired
	}

	// Build pagination request
	paginationReq := buildBillingPaginationRequest(first, after, last, before)

	r.Logger.WithField("tenant_id", tenantID).Info("Fetching invoices connection from Purser")

	resp, err := r.Clients.Purser.ListInvoices(ctx, tenantID, nil, paginationReq)
	if err != nil {
		return nil, fmt.Errorf("failed to load invoices: %w", err)
	}

	// Build edges with keyset cursors
	edges := make([]*model.InvoiceEdge, len(resp.Invoices))
	for i, invoice := range resp.Invoices {
		cursorTime := invoice.CreatedAt.AsTime()
		if invoice.PeriodStart != nil {
			cursorTime = invoice.PeriodStart.AsTime()
		}
		cursor := pagination.EncodeCursor(cursorTime, invoice.Id)
		edges[i] = &model.InvoiceEdge{
			Cursor: cursor,
			Node:   invoice,
		}
	}

	// Build page info from response pagination
	pageInfo := &model.PageInfo{
		HasPreviousPage: after != nil && *after != "",
		HasNextPage:     resp.Pagination.GetHasNextPage(),
	}
	if len(edges) > 0 {
		pageInfo.StartCursor = &edges[0].Cursor
		pageInfo.EndCursor = &edges[len(edges)-1].Cursor
	}

	edgeNodes := make([]*purserpb.Invoice, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.InvoicesConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   pageInfo,
		TotalCount: int(resp.Pagination.GetTotalCount()),
	}, nil
}

// DoGetPayment returns one payment owned by the authenticated tenant.
func (r *Resolver) DoGetPayment(ctx context.Context, id string) (*purserpb.Payment, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		for _, payment := range demo.GenerateBillingStatus().GetRecentPayments() {
			if payment.GetId() == id {
				return payment, nil
			}
		}
		return nil, errDemoUnavailable("Payment")
	}
	if ctxkeys.GetTenantID(ctx) == "" {
		return nil, middleware.ErrTenantContextRequired
	}
	payment, err := r.Clients.Purser.GetPayment(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to load payment: %w", err)
	}
	return payment, nil
}

// DoGetPaymentsConnection returns tenant-owned payments using Purser's keyset
// pagination. Filters never replace the authenticated tenant constraint.
func (r *Resolver) DoGetPaymentsConnection(ctx context.Context, first *int, after *string, last *int, before *string, invoiceID, paymentStatus, method *string) (*model.InvoicePaymentsConnection, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		payments := demo.GenerateBillingStatus().GetRecentPayments()
		edges := make([]*model.InvoicePaymentEdge, 0, len(payments))
		for _, payment := range payments {
			if payment == nil || payment.GetCreatedAt() == nil {
				continue
			}
			edges = append(edges, &model.InvoicePaymentEdge{
				Cursor: pagination.EncodeCursor(payment.GetCreatedAt().AsTime(), payment.GetId()),
				Node:   payment,
			})
		}
		nodes := make([]*purserpb.Payment, 0, len(edges))
		for _, edge := range edges {
			nodes = append(nodes, edge.Node)
		}
		return &model.InvoicePaymentsConnection{
			Edges: edges, Nodes: nodes, PageInfo: &model.PageInfo{}, TotalCount: len(nodes),
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" && !middleware.IsDemoMode(ctx) {
		return nil, middleware.ErrTenantContextRequired
	}
	resp, err := r.Clients.Purser.ListPayments(ctx, &purserpb.ListPaymentsRequest{
		TenantId: tenantID, InvoiceId: invoiceID, Status: paymentStatus, Method: method,
		Pagination: buildBillingPaginationRequest(first, after, last, before),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list payments: %w", err)
	}
	edges := make([]*model.InvoicePaymentEdge, 0, len(resp.GetPayments()))
	for _, payment := range resp.GetPayments() {
		if payment == nil || payment.GetCreatedAt() == nil {
			continue
		}
		edges = append(edges, &model.InvoicePaymentEdge{
			Cursor: pagination.EncodeCursor(payment.GetCreatedAt().AsTime(), payment.GetId()),
			Node:   payment,
		})
	}
	nodes := make([]*purserpb.Payment, 0, len(edges))
	for _, edge := range edges {
		nodes = append(nodes, edge.Node)
	}
	pageInfo := &model.PageInfo{
		HasPreviousPage: resp.GetPagination().GetHasPreviousPage(),
		HasNextPage:     resp.GetPagination().GetHasNextPage(),
	}
	if len(edges) > 0 {
		pageInfo.StartCursor = &edges[0].Cursor
		pageInfo.EndCursor = &edges[len(edges)-1].Cursor
	}
	return &model.InvoicePaymentsConnection{
		Edges: edges, Nodes: nodes, PageInfo: pageInfo,
		TotalCount: int(resp.GetPagination().GetTotalCount()),
	}, nil
}

// DoGetUsageRecordsConnection returns a Relay-style connection for usage records
func (r *Resolver) DoGetUsageRecordsConnection(ctx context.Context, timeRange *model.TimeRangeInput, first *int, after *string, last *int, before *string) (*model.UsageRecordsConnection, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic usage records connection")
		records := demo.GenerateUsageRecords()
		return r.buildUsageRecordsConnection(records, first, after), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	// Build time range (required by Purser)
	tr := buildUsageTimeRange(timeRange, 30*24*time.Hour)

	// Build pagination request
	paginationReq := buildBillingPaginationRequest(first, after, last, before)

	r.Logger.WithField("tenant_id", tenantID).Info("Fetching usage records connection from Purser")

	resp, err := r.Clients.Purser.GetUsageRecords(ctx, tenantID, "", "", tr, paginationReq)
	if err != nil {
		return nil, fmt.Errorf("failed to load usage records: %w", err)
	}

	// Build edges with keyset cursors
	edges := make([]*model.UsageRecordEdge, len(resp.UsageRecords))
	for i, record := range resp.UsageRecords {
		cursorTime := record.CreatedAt.AsTime()
		if record.PeriodStart != nil {
			cursorTime = record.PeriodStart.AsTime()
		}
		cursor := pagination.EncodeCursor(cursorTime, record.Id)
		edges[i] = &model.UsageRecordEdge{
			Cursor: cursor,
			Node:   record,
		}
	}

	// Build page info from response pagination
	pageInfo := &model.PageInfo{
		HasPreviousPage: after != nil && *after != "",
		HasNextPage:     resp.Pagination.GetHasNextPage(),
	}
	if len(edges) > 0 {
		pageInfo.StartCursor = &edges[0].Cursor
		pageInfo.EndCursor = &edges[len(edges)-1].Cursor
	}

	edgeNodes := make([]*purserpb.UsageRecord, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.UsageRecordsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   pageInfo,
		TotalCount: int(resp.Pagination.GetTotalCount()),
	}, nil
}

// buildBillingPaginationRequest creates a proto pagination request from GraphQL params
func buildBillingPaginationRequest(first *int, after *string, last *int, before *string) *commonpb.CursorPaginationRequest {
	req := &commonpb.CursorPaginationRequest{}

	if first != nil {
		limit := pagination.ClampLimit(*first)
		req.First = int32(limit)
	} else if last == nil {
		req.First = int32(pagination.DefaultLimit)
	}

	if after != nil && *after != "" {
		req.After = after
	}

	if last != nil {
		limit := pagination.ClampLimit(*last)
		req.Last = int32(limit)
	}

	if before != nil && *before != "" {
		req.Before = before
	}

	return req
}

// buildInvoicesConnection is a helper for demo mode
func (r *Resolver) buildInvoicesConnection(invoices []*purserpb.Invoice, first *int, after *string) *model.InvoicesConnection {
	limit := pagination.DefaultLimit
	if first != nil {
		limit = pagination.ClampLimit(*first)
	}

	if len(invoices) > limit {
		invoices = invoices[:limit]
	}

	edges := make([]*model.InvoiceEdge, len(invoices))
	for i, invoice := range invoices {
		cursorTime := invoice.CreatedAt.AsTime()
		if invoice.PeriodStart != nil {
			cursorTime = invoice.PeriodStart.AsTime()
		}
		cursor := pagination.EncodeCursor(cursorTime, invoice.Id)
		edges[i] = &model.InvoiceEdge{
			Cursor: cursor,
			Node:   invoice,
		}
	}

	pageInfo := &model.PageInfo{
		HasPreviousPage: after != nil && *after != "",
		HasNextPage:     false,
	}
	if len(edges) > 0 {
		pageInfo.StartCursor = &edges[0].Cursor
		pageInfo.EndCursor = &edges[len(edges)-1].Cursor
	}

	edgeNodes := make([]*purserpb.Invoice, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.InvoicesConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   pageInfo,
		TotalCount: len(invoices),
	}
}

// buildUsageRecordsConnection is a helper for demo mode
func (r *Resolver) buildUsageRecordsConnection(records []*purserpb.UsageRecord, first *int, after *string) *model.UsageRecordsConnection {
	limit := pagination.DefaultLimit
	if first != nil {
		limit = pagination.ClampLimit(*first)
	}

	if len(records) > limit {
		records = records[:limit]
	}

	edges := make([]*model.UsageRecordEdge, len(records))
	for i, record := range records {
		cursorTime := record.CreatedAt.AsTime()
		if record.PeriodStart != nil {
			cursorTime = record.PeriodStart.AsTime()
		}
		cursor := pagination.EncodeCursor(cursorTime, record.Id)
		edges[i] = &model.UsageRecordEdge{
			Cursor: cursor,
			Node:   record,
		}
	}

	pageInfo := &model.PageInfo{
		HasPreviousPage: after != nil && *after != "",
		HasNextPage:     false,
	}
	if len(edges) > 0 {
		pageInfo.StartCursor = &edges[0].Cursor
		pageInfo.EndCursor = &edges[len(edges)-1].Cursor
	}

	edgeNodes := make([]*purserpb.UsageRecord, 0, len(edges))
	for _, edge := range edges {
		if edge != nil {
			edgeNodes = append(edgeNodes, edge.Node)
		}
	}

	return &model.UsageRecordsConnection{
		Edges:      edges,
		Nodes:      edgeNodes,
		PageInfo:   pageInfo,
		TotalCount: len(records),
	}
}

// DoGetBillingTiers returns available billing tiers
func (r *Resolver) DoGetBillingTiers(ctx context.Context) ([]*purserpb.BillingTier, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic billing tiers")
		return demo.GenerateBillingTiers(), nil
	}

	r.Logger.Info("Fetching billing tiers from Purser")

	resp, err := r.Clients.Purser.GetBillingTiers(ctx, false, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to load billing tiers: %w", err)
	}

	result := make([]*purserpb.BillingTier, len(resp.Tiers))
	copy(result, resp.Tiers)

	return result, nil
}

// DoGetInvoices returns tenant invoices
func (r *Resolver) DoGetInvoices(ctx context.Context) ([]*purserpb.Invoice, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic invoices")
		return demo.GenerateInvoices(), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Fetching invoices from Purser")

	resp, err := r.Clients.Purser.ListInvoices(ctx, tenantID, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to load invoices: %w", err)
	}

	result := make([]*purserpb.Invoice, len(resp.Invoices))
	copy(result, resp.Invoices)

	return result, nil
}

// DoGetInvoice returns a specific invoice by ID
func (r *Resolver) DoGetInvoice(ctx context.Context, id string) (*purserpb.Invoice, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		if invoices := demo.GenerateInvoices(); len(invoices) > 0 {
			return invoices[0], nil
		}
		return nil, errDemoUnavailable("Invoices")
	}
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	r.Logger.WithField("tenant_id", tenantID).WithField("invoice_id", id).Info("Fetching invoice from Purser")

	// Get the specific invoice by ID
	resp, err := r.Clients.Purser.GetInvoice(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to load invoice: %w", err)
	}

	if resp.Invoice == nil {
		return nil, fmt.Errorf("invoice not found")
	}

	return resp.Invoice, nil
}

// DoGetBillingStatus returns current billing status for tenant
func (r *Resolver) DoGetBillingStatus(ctx context.Context) (*purserpb.BillingStatusResponse, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic billing status")
		return demo.GenerateBillingStatus(), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Getting billing status")

	// Get full billing status from Purser
	status, err := r.Clients.Purser.GetBillingStatus(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to get billing status: %w", err)
	}

	if status == nil {
		return nil, fmt.Errorf("failed to get billing status: empty response")
	}

	// Ensure tenant ID is set
	if status.TenantId == "" {
		status.TenantId = tenantID
	}

	// Normalize billing status
	if status.BillingStatus == "" {
		status.BillingStatus = "active"
	}

	// NextBillingDate is already in the response from Purser

	return status, nil
}

// DoGetInvoicePreview returns the current draft invoice for the tenant (authoritative preview)
func (r *Resolver) DoGetInvoicePreview(ctx context.Context) (*purserpb.Invoice, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic invoice preview")
		return demo.GenerateInvoicePreview(), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	status := "draft"
	resp, err := r.Clients.Purser.ListInvoices(ctx, tenantID, &status, &commonpb.CursorPaginationRequest{First: 1})
	if err != nil {
		return nil, fmt.Errorf("failed to load invoice preview: %w", err)
	}

	if resp == nil || len(resp.Invoices) == 0 {
		return nil, nil
	}

	return resp.Invoices[0], nil
}

// DoGetLiveUsageSummary returns near-real-time usage summary for the current period.
func (r *Resolver) DoGetLiveUsageSummary(ctx context.Context, periodStart, periodEnd *time.Time) (*periscopepb.LiveUsageSummary, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic live usage summary")
		return demo.GenerateLiveUsageSummary(), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	now := time.Now().UTC()
	start := periodStart
	if start == nil {
		s := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		start = &s
	}
	end := periodEnd
	if end == nil || end.After(now) {
		end = &now
	}

	resp, err := r.Clients.Periscope.GetLiveUsageSummary(ctx, tenantID, &periscope.TimeRangeOpts{
		StartTime: *start,
		EndTime:   *end,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to fetch live usage summary: %w", err)
	}

	return resp.GetSummary(), nil
}

// DoGetTenantUsage returns full tenant usage with maps converted to arrays
func (r *Resolver) DoGetTenantUsage(ctx context.Context, timeRange *model.TimeRangeInput) (*model.TenantUsage, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic tenant usage")
		return demoTenantUsageFromInvoicePreview(demo.GenerateInvoicePreview())
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Getting tenant usage")

	// Determine date range
	var startDate, endDate string
	if timeRange != nil {
		startDate = timeRange.Start.Format("2006-01-02")
		endDate = timeRange.End.Format("2006-01-02")
	} else {
		// Default to current month
		now := time.Now()
		startDate = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		endDate = now.Format("2006-01-02")
	}

	// Get usage from Purser
	usage, err := r.Clients.Purser.GetTenantUsage(ctx, tenantID, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("failed to get tenant usage: %w", err)
	}

	// Convert proto maps to model arrays
	var usageEntries []*model.UsageEntry
	for resourceType, amount := range usage.Usage {
		usageEntries = append(usageEntries, &model.UsageEntry{
			ResourceType: resourceType,
			Amount:       amount,
		})
	}

	var costEntries []*model.CostEntry
	for resourceType, cost := range usage.Costs {
		costEntries = append(costEntries, &model.CostEntry{
			ResourceType: resourceType,
			Cost:         cost,
		})
	}

	return &model.TenantUsage{
		BillingPeriod: usage.BillingPeriod,
		Usage:         usageEntries,
		Costs:         costEntries,
		TotalCost:     usage.TotalCost,
		Currency:      usage.Currency,
		LineItems:     usage.GetLineItems(),
		BaseAmount:    usage.GetBaseAmount(),
		UsageAmount:   usage.GetUsageAmount(),
	}, nil
}

func demoTenantUsageFromInvoicePreview(preview *purserpb.Invoice) (*model.TenantUsage, error) {
	if preview == nil {
		return nil, fmt.Errorf("demo invoice preview missing")
	}

	billingPeriod := time.Now().Format("2006-01")
	if preview.PeriodStart != nil && preview.PeriodEnd != nil {
		billingPeriod = preview.PeriodStart.AsTime().Format("2006-01-02") + " to " + preview.PeriodEnd.AsTime().Format("2006-01-02")
	}

	lineItems := make([]*purserpb.LineItem, 0, len(preview.GetLineItems()))
	var usageEntries []*model.UsageEntry
	var costEntries []*model.CostEntry
	totalCost := 0.0
	for _, item := range preview.GetLineItems() {
		if item.GetLineKey() == "base_subscription" || item.GetMeter() == "" {
			continue
		}
		quantity, err := strconv.ParseFloat(item.GetQuantity(), 64)
		if err != nil {
			return nil, fmt.Errorf("demo line item %q quantity: %w", item.GetLineKey(), err)
		}
		total, err := strconv.ParseFloat(item.GetTotal(), 64)
		if err != nil {
			return nil, fmt.Errorf("demo line item %q total: %w", item.GetLineKey(), err)
		}
		lineItems = append(lineItems, item)
		usageEntries = append(usageEntries, &model.UsageEntry{ResourceType: item.GetMeter(), Amount: quantity})
		costEntries = append(costEntries, &model.CostEntry{ResourceType: item.GetMeter(), Cost: total})
		totalCost += total
	}

	return &model.TenantUsage{
		BillingPeriod: billingPeriod,
		Usage:         usageEntries,
		Costs:         costEntries,
		TotalCost:     totalCost,
		Currency:      preview.GetCurrency(),
		LineItems:     lineItems,
		BaseAmount:    strconv.FormatFloat(preview.GetBaseAmount(), 'f', 2, 64),
		UsageAmount:   strconv.FormatFloat(preview.GetMeteredAmount(), 'f', 2, 64),
	}, nil
}

// DoGetUsageRecords returns usage records for tenant
func (r *Resolver) DoGetUsageRecords(ctx context.Context, timeRange *model.TimeRangeInput) ([]*purserpb.UsageRecord, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic usage records")
		return demo.GenerateUsageRecords(), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Getting usage records")

	// Build time range for usage records
	tr := buildUsageTimeRange(timeRange, 30*24*time.Hour)

	resp, err := r.Clients.Purser.GetUsageRecords(ctx, tenantID, "", "", tr, &commonpb.CursorPaginationRequest{First: 500})
	if err != nil {
		return nil, fmt.Errorf("failed to get usage records: %w", err)
	}

	return resp.UsageRecords, nil
}

// DoGetUsageAggregates returns rollup-backed aggregates for usage charts
func (r *Resolver) DoGetUsageAggregates(ctx context.Context, timeRange *model.TimeRangeInput, granularity string, usageTypes []string) ([]*purserpb.UsageAggregate, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic usage aggregates")
		records := demo.GenerateUsageRecords()
		return buildUsageAggregates(records, timeRange, granularity, usageTypes), nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	tr := buildUsageTimeRange(timeRange, 30*24*time.Hour)

	resp, err := r.Clients.Purser.GetUsageAggregates(ctx, tenantID, tr, granularity, usageTypes)
	if err != nil {
		return nil, fmt.Errorf("failed to get usage aggregates: %w", err)
	}

	return resp.Aggregates, nil
}

func buildUsageTimeRange(timeRange *model.TimeRangeInput, defaultWindow time.Duration) *commonpb.TimeRange {
	if timeRange == nil {
		end := time.Now()
		start := end.Add(-defaultWindow)
		return &commonpb.TimeRange{
			Start: timestamppb.New(start),
			End:   timestamppb.New(end),
		}
	}
	return &commonpb.TimeRange{
		Start: timestamppb.New(timeRange.Start),
		End:   timestamppb.New(timeRange.End),
	}
}

func buildUsageAggregates(records []*purserpb.UsageRecord, timeRange *model.TimeRangeInput, granularity string, usageTypes []string) []*purserpb.UsageAggregate {
	type key struct {
		usageType string
		start     time.Time
	}

	usageTypeFilter := map[string]bool{}
	for _, t := range usageTypes {
		usageTypeFilter[t] = true
	}

	startTime := time.Time{}
	endTime := time.Time{}
	if timeRange != nil {
		startTime = timeRange.Start
		endTime = timeRange.End
	}

	buckets := map[key]*purserpb.UsageAggregate{}

	for _, record := range records {
		if record == nil {
			continue
		}
		if len(usageTypeFilter) > 0 && !usageTypeFilter[record.UsageType] {
			continue
		}

		ts := record.CreatedAt.AsTime()
		if record.PeriodStart != nil {
			ts = record.PeriodStart.AsTime()
		}

		if !startTime.IsZero() && ts.Before(startTime) {
			continue
		}
		if !endTime.IsZero() && ts.After(endTime) {
			continue
		}

		bucketStart, bucketEnd := bucketForGranularity(ts, granularity)
		k := key{usageType: record.UsageType, start: bucketStart}
		if _, ok := buckets[k]; !ok {
			buckets[k] = &purserpb.UsageAggregate{
				UsageType:   record.UsageType,
				UsageValue:  0,
				Granularity: granularity,
				PeriodStart: timestamppb.New(bucketStart),
				PeriodEnd:   timestamppb.New(bucketEnd),
			}
		}
		buckets[k].UsageValue += record.UsageValue
	}

	result := make([]*purserpb.UsageAggregate, 0, len(buckets))
	for _, agg := range buckets {
		result = append(result, agg)
	}
	sort.Slice(result, func(i, j int) bool {
		a := result[i].GetPeriodStart()
		b := result[j].GetPeriodStart()
		if a == nil || b == nil {
			return result[i].UsageType < result[j].UsageType
		}
		return a.AsTime().Before(b.AsTime())
	})

	return result
}

func bucketForGranularity(ts time.Time, granularity string) (time.Time, time.Time) {
	switch granularity {
	case "monthly":
		start := time.Date(ts.Year(), ts.Month(), 1, 0, 0, 0, 0, ts.Location())
		return start, start.AddDate(0, 1, 0)
	case "daily":
		start := time.Date(ts.Year(), ts.Month(), ts.Day(), 0, 0, 0, 0, ts.Location())
		return start, start.Add(24 * time.Hour)
	default:
		start := ts.Truncate(time.Hour)
		return start, start.Add(time.Hour)
	}
}

// DoCreatePayment processes a payment
func (r *Resolver) DoCreatePayment(ctx context.Context, input model.CreatePaymentInput) (*purserpb.PaymentResponse, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	purserMethod, methodErr := purserPaymentMethod(input.Method)
	if methodErr != nil {
		return nil, methodErr
	}

	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic payment")
		amount, cur, ok := demoInvoicePaymentAmount(input.InvoiceID)
		if !ok {
			return nil, fmt.Errorf("invoice not found: %s", input.InvoiceID)
		}
		resp := &purserpb.PaymentResponse{
			Id:        "payment_demo_" + time.Now().Format("20060102150405"),
			Amount:    amount,
			Currency:  cur,
			Status:    "pending",
			Method:    purserMethod,
			CreatedAt: timestamppb.Now(),
			ExpiresAt: timestamppb.New(time.Now().Add(30 * time.Minute)),
			Fx:        demo.DemoConversion(int64(math.Round(amount*100)), time.Now()),
		}
		switch purserMethod {
		case "crypto_usdc":
			resp.WalletAddress = "0x000000000000000000000000000000000000dEaD"
			baseUnits := demoCryptoBaseUnits(amount, "1", 6)
			resp.ExpectedAmountBaseUnits = baseUnits.String()
			resp.ExpectedAmountToken = demoTokenAmount(baseUnits, 6)
			resp.QuotedPriceUsd = "1.00"
			resp.QuoteSource = "demo"
			resp.AssetSymbol = "USDC"
			resp.Network = "arbitrum"
			resp.QuotedAt = resp.CreatedAt
		case "crypto_eth":
			resp.WalletAddress = "0x000000000000000000000000000000000000dEaD"
			baseUnits := demoCryptoBaseUnits(amount, "3000", 18)
			resp.ExpectedAmountBaseUnits = baseUnits.String()
			resp.ExpectedAmountToken = demoTokenAmount(baseUnits, 18)
			resp.QuotedPriceUsd = "3000.00"
			resp.QuoteSource = "demo"
			resp.AssetSymbol = "ETH"
			resp.Network = "arbitrum"
			resp.QuotedAt = resp.CreatedAt
		case "card":
			resp.PaymentUrl = "/account/billing?payment=demo"
		}
		return resp, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, middleware.ErrTenantContextRequired
	}

	r.Logger.WithField("tenant_id", tenantID).
		WithField("method", input.Method).
		Info("Creating payment")

	returnURL := ""
	if input.ReturnURL != nil {
		returnURL = *input.ReturnURL
	}

	paymentReq := &purserpb.PaymentRequest{
		InvoiceId: input.InvoiceID,
		Method:    purserMethod,
		ReturnUrl: returnURL,
	}

	resp, err := r.Clients.Purser.CreatePayment(ctx, paymentReq)
	if err != nil {
		r.Logger.WithError(err).
			WithField("tenant_id", tenantID).
			WithField("invoice_id", input.InvoiceID).
			Error("Failed to create payment")
		return nil, fmt.Errorf("failed to create payment: %w", err)
	}

	return resp, nil
}

func demoCryptoBaseUnits(amount float64, priceUSD string, tokenDecimals int32) *big.Int {
	price := new(big.Rat)
	if _, ok := price.SetString(priceUSD); !ok || price.Sign() <= 0 {
		return big.NewInt(0)
	}
	amountRat := new(big.Rat)
	if _, ok := amountRat.SetString(strconv.FormatFloat(amount, 'f', 2, 64)); !ok || amountRat.Sign() <= 0 {
		return big.NewInt(0)
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tokenDecimals)), nil)
	baseUnits := new(big.Rat).Mul(new(big.Rat).Quo(amountRat, price), new(big.Rat).SetInt(scale))
	return ceilRat(baseUnits)
}

func demoTokenAmount(baseUnits *big.Int, tokenDecimals int32) string {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(tokenDecimals)), nil)
	return new(big.Rat).SetFrac(baseUnits, scale).FloatString(int(tokenDecimals))
}

func ceilRat(v *big.Rat) *big.Int {
	quotient, remainder := new(big.Int).QuoRem(v.Num(), v.Denom(), new(big.Int))
	if remainder.Sign() > 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	return quotient
}

func purserPaymentMethod(method model.PaymentMethod) (string, error) {
	switch strings.ToUpper(string(method)) {
	case "CARD":
		return "card", nil
	case "CRYPTO_ETH":
		return "crypto_eth", nil
	case "CRYPTO_USDC":
		return "crypto_usdc", nil
	default:
		return "", fmt.Errorf("unsupported payment method %q", method)
	}
}

func demoInvoicePaymentAmount(invoiceID string) (float64, string, bool) {
	for _, inv := range demo.GenerateInvoices() {
		if inv.GetId() == invoiceID {
			currency := inv.GetCurrency()
			if currency == "" {
				currency = billing.LedgerCurrency
			}
			return inv.GetAmount(), currency, true
		}
	}
	return 0, "", false
}

// DoSubmitX402Payment settles an x402 payment payload and credits the billable tenant.
func (r *Resolver) DoSubmitX402Payment(ctx context.Context, payment string, resource *string) (model.SubmitX402PaymentResult, error) {
	payment = strings.TrimSpace(payment)
	if payment == "" {
		return &model.ValidationError{Message: "payment is required"}, nil
	}
	if r.Clients == nil || r.Clients.Purser == nil {
		return &model.ValidationError{Message: "x402 settlement unavailable"}, nil
	}

	authTenantID := ctxkeys.GetTenantID(ctx)
	resourceValue := ""
	if resource != nil {
		resourceValue = strings.TrimSpace(*resource)
	}

	clientIP := ""
	if ginCtx, ok := ctx.Value(ctxkeys.KeyGinContext).(*gin.Context); ok && ginCtx != nil {
		clientIP = sharedmw.AttributedClientIP(ginCtx)
	}

	settleResult, settleErr := x402.SettleX402Payment(ctx, x402.SettlementOptions{
		PaymentHeader:          payment,
		Resource:               resourceValue,
		AuthTenantID:           authTenantID,
		ClientIP:               clientIP,
		Purser:                 r.Clients.Purser,
		Commodore:              r.Clients.Commodore,
		AllowUnresolvedCreator: false,
		Logger:                 r.Logger,
		AuthorizeTarget: func(authCtx context.Context, resourceKind, targetTenantID string) error {
			return middleware.RequireX402Target(authCtx, resourceKind, targetTenantID, false)
		},
	})
	if settleErr != nil {
		switch settleErr.Code {
		case x402.ErrAuthRequired, x402.ErrTargetMismatch:
			return &model.AuthError{Message: settleErr.Message}, nil
		case x402.ErrResourceNotFound:
			resourceType := "Resource"
			if settleErr.ResourceType != "" {
				resourceType = settleErr.ResourceType
			}
			resourceID := ""
			if settleErr.ResourceID != "" {
				resourceID = settleErr.ResourceID
			}
			return &model.NotFoundError{
				Message:      settleErr.Message,
				Code:         strPtr("NOT_FOUND"),
				ResourceType: resourceType,
				ResourceID:   resourceID,
			}, nil
		case x402.ErrBillingDetailsRequired:
			return &model.ValidationError{Message: settleErr.Message, Code: strPtr("BILLING_DETAILS_REQUIRED")}, nil
		default:
			return &model.ValidationError{Message: settleErr.Message}, nil
		}
	}
	if settleResult == nil || settleResult.Settle == nil || !settleResult.Settle.Success {
		return &model.ValidationError{Message: "payment settlement failed"}, nil
	}

	credited := int(settleResult.Settle.CreditedCents)
	newBalance := int(settleResult.Settle.NewBalanceCents)
	txHash := strings.TrimSpace(settleResult.Settle.TxHash)
	var txHashPtr *string
	if txHash != "" {
		txHashPtr = &txHash
	}

	return &model.X402PaymentResult{
		Success:         true,
		IsAuthOnly:      false,
		TenantID:        settleResult.TargetTenantID,
		WalletAddress:   settleResult.PayerAddress,
		CreditedCents:   credited,
		NewBalanceCents: &newBalance,
		TxHash:          txHashPtr,
		Message:         fmt.Sprintf("Payment successful! %d cents credited to tenant %s.", settleResult.Settle.CreditedCents, settleResult.TargetTenantID),
	}, nil
}

// DoUpdateSubscriptionCustomTerms updates custom billing terms for a tenant subscription
func (r *Resolver) DoUpdateSubscriptionCustomTerms(ctx context.Context, tenantID string, input model.UpdateSubscriptionCustomTermsInput) (*purserpb.TenantSubscription, error) {
	// Per-tenant prices and entitlement overrides are platform policy, not a
	// tenant billing preference. API-token billing scopes deliberately do not
	// imply the platform-operator grant.
	if err := r.RequirePlatformOperator(ctx); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic subscription update")
		return demo.GenerateBillingStatus().Subscription, nil
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Updating subscription custom terms")

	// Build the update request
	req := &purserpb.UpdateSubscriptionRequest{TenantId: tenantID}
	if input.Reason != nil {
		req.Reason = strings.TrimSpace(*input.Reason)
	}

	// Convert custom features input to proto
	if input.CustomFeatures != nil {
		features := &purserpb.BillingFeatures{}
		if input.CustomFeatures.SupportLevel != nil {
			features.SupportLevel = *input.CustomFeatures.SupportLevel
		}
		if input.CustomFeatures.SLA != nil {
			features.Sla = *input.CustomFeatures.SLA
		}
		req.CustomFeatures = features
	}

	// Pricing rule overrides — pass-through to Purser. The header update and
	// override writes commit in a single subscription-update transaction.
	if input.PricingOverrides != nil {
		if len(input.PricingOverrides) == 0 {
			req.ClearPricingOverrides = true
		} else {
			rules := make([]*purserpb.PricingRule, 0, len(input.PricingOverrides))
			for _, r := range input.PricingOverrides {
				rule := &purserpb.PricingRule{
					Meter:            r.Meter,
					Model:            r.Model,
					Currency:         r.Currency,
					IncludedQuantity: r.IncludedQuantity,
					UnitPrice:        r.UnitPrice,
				}
				if r.ConfigJSON != nil {
					rule.ConfigJson = *r.ConfigJSON
				}
				rules = append(rules, rule)
			}
			req.PricingOverrides = rules
		}
	}

	if input.ExpectedEntitlementOverrides != nil {
		req.CheckEntitlementOverrides = true
		req.ExpectedEntitlementOverrides = make(map[string]string, len(input.ExpectedEntitlementOverrides))
		for _, entry := range input.ExpectedEntitlementOverrides {
			req.ExpectedEntitlementOverrides[entry.Key] = entry.Value
		}
	}
	if input.EntitlementOverrides != nil {
		if len(input.EntitlementOverrides) == 0 {
			req.ClearEntitlementOverrides = true
		} else {
			ents := make(map[string]string, len(input.EntitlementOverrides))
			for _, e := range input.EntitlementOverrides {
				ents[e.Key] = e.Value
			}
			req.EntitlementOverrides = ents
		}
	}

	// Call Purser to update the subscription
	var subscription *purserpb.TenantSubscription
	var err error
	if req.GetCheckEntitlementOverrides() {
		subscription, err = r.Clients.Purser.UpdateSubscriptionWithEntitlementReview(ctx, req)
	} else {
		subscription, err = r.Clients.Purser.UpdateSubscription(ctx, req)
	}
	if status.Code(err) == codes.Unimplemented {
		return nil, middleware.InvalidInput("Upgrade Purser before applying reviewed entitlement edits.")
	}
	if err != nil {
		r.Logger.WithError(err).
			WithField("tenant_id", tenantID).
			Error("Failed to update subscription custom terms")
		return nil, fmt.Errorf("failed to update subscription: %w", err)
	}

	return subscription, nil
}

// ============================================================================
// PREPAID BALANCE RESOLVERS
// ============================================================================

// DoGetPrepaidBalance returns the current prepaid balance for the tenant
func (r *Resolver) DoGetPrepaidBalance(ctx context.Context) (*model.PrepaidBalance, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic prepaid balance")
		return &model.PrepaidBalance{
			ID:                       "demo-balance-001",
			TenantID:                 "demo-tenant",
			BalanceCents:             4523,
			ReservedBalanceCents:     173,
			AvailableBalanceCents:    4350,
			Currency:                 billing.LedgerCurrency,
			LowBalanceThresholdCents: 500,
			IsLowBalance:             false,
			DrainRateCentsPerHour:    12,
			CreatedAt:                time.Now().Add(-30 * 24 * time.Hour),
			UpdatedAt:                time.Now().Add(-1 * time.Hour),
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, fmt.Errorf("tenant_id required")
	}

	resp, err := r.Clients.Purser.GetPrepaidBalance(ctx, tenantID)
	if err != nil {
		// NotFound is expected for tenants without prepaid balance - return nil, not an error
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}

	return &model.PrepaidBalance{
		PaymentGrace:             resp.GetPaymentGrace(),
		ID:                       resp.Id,
		TenantID:                 resp.TenantId,
		BalanceCents:             int(resp.BalanceCents),
		ReservedBalanceCents:     int(resp.ReservedBalanceCents),
		AvailableBalanceCents:    int(resp.AvailableBalanceCents),
		Currency:                 resp.Currency,
		LowBalanceThresholdCents: int(resp.LowBalanceThresholdCents),
		IsLowBalance:             resp.IsLowBalance,
		DrainRateCentsPerHour:    int(resp.DrainRateCentsPerHour),
		CreatedAt:                resp.CreatedAt.AsTime(),
		UpdatedAt:                resp.UpdatedAt.AsTime(),
	}, nil
}

// DoGetBalanceTransactionsConnection returns paginated balance transactions for the tenant
func (r *Resolver) DoGetBalanceTransactionsConnection(ctx context.Context, page *model.ConnectionInput, transactionType *string, timeRange *model.TimeRangeInput) (*model.BalanceTransactionsConnection, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic balance transactions")
		now := time.Now()
		desc1 := "Crypto top-up: 0.05 ETH"
		desc2 := "Usage: 2.3 viewer-hours @ $0.01/hr"
		return &model.BalanceTransactionsConnection{
			Edges: []*model.BalanceTransactionEdge{
				{Cursor: "tx-001", Node: &model.BalanceTransaction{
					ID: "tx-001", TenantID: "demo-tenant", AmountCents: 5000, BalanceAfterCents: 4523,
					TransactionType: "topup", Description: &desc1, CreatedAt: now.Add(-24 * time.Hour),
				}},
				{Cursor: "tx-002", Node: &model.BalanceTransaction{
					ID: "tx-002", TenantID: "demo-tenant", AmountCents: -23, BalanceAfterCents: 4523,
					TransactionType: "usage", Description: &desc2, CreatedAt: now.Add(-1 * time.Hour),
				}},
			},
			Nodes: []*model.BalanceTransaction{},
			PageInfo: &model.PageInfo{
				HasNextPage:     false,
				HasPreviousPage: false,
			},
			TotalCount: 2,
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, fmt.Errorf("tenant_id required")
	}

	// Convert time range
	var pbTimeRange *commonpb.TimeRange
	if timeRange != nil {
		pbTimeRange = &commonpb.TimeRange{
			Start: timestamppb.New(timeRange.Start),
			End:   timestamppb.New(timeRange.End),
		}
	}

	// Build bidirectional pagination request
	var first, last *int
	var after, before *string
	if page != nil {
		first, after, last, before = page.First, page.After, page.Last, page.Before
	}
	paginationReq := buildBillingPaginationRequest(first, after, last, before)

	resp, err := r.Clients.Purser.ListBalanceTransactions(ctx, tenantID, transactionType, pbTimeRange, paginationReq)
	if err != nil {
		return nil, err
	}

	// Convert to GraphQL types
	edges := make([]*model.BalanceTransactionEdge, 0, len(resp.Transactions))
	nodes := make([]*model.BalanceTransaction, 0, len(resp.Transactions))

	for _, tx := range resp.Transactions {
		node := &model.BalanceTransaction{
			ID:                tx.Id,
			TenantID:          tx.TenantId,
			AmountCents:       int(tx.AmountCents),
			BalanceAfterCents: int(tx.BalanceAfterCents),
			TransactionType:   tx.TransactionType,
			CreatedAt:         tx.CreatedAt.AsTime(),
		}
		if tx.Description != "" {
			node.Description = &tx.Description
		}
		if tx.ReferenceId != nil {
			node.ReferenceID = tx.ReferenceId
		}
		if tx.ReferenceType != nil {
			node.ReferenceType = tx.ReferenceType
		}

		edges = append(edges, &model.BalanceTransactionEdge{
			Cursor: tx.Id,
			Node:   node,
		})
		nodes = append(nodes, node)
	}

	// Build page info from backend response
	pag := resp.GetPagination()
	pageInfo := &model.PageInfo{
		HasPreviousPage: pag.GetHasPreviousPage(),
		HasNextPage:     pag.GetHasNextPage(),
	}
	if pag.GetStartCursor() != "" {
		sc := pag.GetStartCursor()
		pageInfo.StartCursor = &sc
	}
	if pag.GetEndCursor() != "" {
		ec := pag.GetEndCursor()
		pageInfo.EndCursor = &ec
	}

	return &model.BalanceTransactionsConnection{
		Edges:      edges,
		Nodes:      nodes,
		PageInfo:   pageInfo,
		TotalCount: int(pag.GetTotalCount()),
	}, nil
}

// NOTE: DoAdjustPrepaidBalance is NOT exposed in GraphQL.
// Admin balance adjustments go through CLI → direct gRPC to Purser.
// The gRPC AdjustBalance method exists in Purser for CLI use.

// ============================================================================
// STRIPE CHECKOUT OPERATIONS
// ============================================================================

// DoCreateStripeCheckout creates a Stripe Checkout Session for subscription setup
func (r *Resolver) DoCreateStripeCheckout(ctx context.Context, tierID, billingPeriod, successURL, cancelURL string) (model.StripeCheckoutResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic Stripe checkout")
		return &model.StripeCheckoutSession{
			SessionID:   "cs_demo_" + time.Now().Format("20060102150405"),
			CheckoutURL: "https://checkout.stripe.com/demo",
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return &model.AuthError{Message: "Authentication required"}, nil
	}

	r.Logger.WithField("tenant_id", tenantID).WithField("tier_id", tierID).Info("Creating Stripe checkout session")

	resp, err := r.Clients.Purser.CreateStripeCheckoutSession(ctx, tenantID, tierID, billingPeriod, successURL, cancelURL)
	if err != nil {
		r.Logger.WithError(err).WithField("tenant_id", tenantID).Log(gatewayerrors.LogLevel(err), "Failed to create Stripe checkout")
		return billingMutationError(err, "Failed to create checkout session", "", "tier_id"), nil
	}

	return &model.StripeCheckoutSession{
		SessionID:   resp.SessionId,
		CheckoutURL: resp.CheckoutUrl,
	}, nil
}

// DoCreateStripeBillingPortal creates a Stripe Billing Portal session
func (r *Resolver) DoCreateStripeBillingPortal(ctx context.Context, returnURL string) (model.StripeBillingPortalResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic Stripe billing portal")
		return &model.StripeBillingPortalSession{
			PortalURL: "https://billing.stripe.com/demo",
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return &model.AuthError{Message: "Authentication required"}, nil
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Creating Stripe billing portal session")

	resp, err := r.Clients.Purser.CreateStripeBillingPortal(ctx, tenantID, returnURL)
	if err != nil {
		r.Logger.WithError(err).WithField("tenant_id", tenantID).Log(gatewayerrors.LogLevel(err), "Failed to create Stripe billing portal")
		return billingMutationError(err, "Failed to create billing portal", "", ""), nil
	}

	return &model.StripeBillingPortalSession{
		PortalURL: resp.PortalUrl,
	}, nil
}

// ============================================================================
// MOLLIE CHECKOUT OPERATIONS
// ============================================================================

// DoCreateMollieFirstPayment creates a Mollie first payment to establish a mandate
func (r *Resolver) DoCreateMollieFirstPayment(ctx context.Context, tierID, method, redirectURL string) (model.MollieFirstPaymentResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic Mollie first payment")
		ts := time.Now().Format("20060102150405")
		return &model.MollieFirstPayment{
			PaymentID:  "tr_demo" + ts[:8],
			CustomerID: "cst_demo" + ts[:8],
			PaymentURL: "https://www.mollie.com/demo/checkout",
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return &model.AuthError{Message: "Authentication required"}, nil
	}

	r.Logger.WithField("tenant_id", tenantID).WithField("tier_id", tierID).WithField("method", method).Info("Creating Mollie first payment")

	resp, err := r.Clients.Purser.CreateMollieFirstPayment(ctx, tenantID, tierID, method, redirectURL)
	if err != nil {
		r.Logger.WithError(err).WithField("tenant_id", tenantID).Log(gatewayerrors.LogLevel(err), "Failed to create Mollie first payment")
		return billingMutationError(err, "Failed to create payment", "", "tier_id"), nil
	}

	return &model.MollieFirstPayment{
		PaymentID:  resp.PaymentId,
		CustomerID: resp.MollieCustomerId,
		PaymentURL: resp.PaymentUrl,
	}, nil
}

// DoCreateMollieSubscription creates a Mollie subscription after mandate is valid
func (r *Resolver) DoCreateMollieSubscription(ctx context.Context, tierID, mandateID string, description *string) (model.MollieSubscriptionResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic Mollie subscription")
		ts := time.Now().Format("20060102150405")
		return &model.MollieSubscription{
			SubscriptionID:  "sub_demo" + ts[:8],
			Status:          "active",
			NextPaymentDate: nil,
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return &model.AuthError{Message: "Authentication required"}, nil
	}

	desc := ""
	if description != nil {
		desc = *description
	}

	r.Logger.WithField("tenant_id", tenantID).WithField("tier_id", tierID).WithField("mandate_id", mandateID).Info("Creating Mollie subscription")

	resp, err := r.Clients.Purser.CreateMollieSubscription(ctx, tenantID, tierID, mandateID, desc)
	if err != nil {
		r.Logger.WithError(err).WithField("tenant_id", tenantID).Log(gatewayerrors.LogLevel(err), "Failed to create Mollie subscription")
		return billingMutationError(err, "Failed to create subscription", "", "tier_id"), nil
	}

	var nextPaymentDate *string
	if resp.NextPaymentDate != "" {
		nextPaymentDate = &resp.NextPaymentDate
	}

	return &model.MollieSubscription{
		SubscriptionID:  resp.SubscriptionId,
		Status:          resp.Status,
		NextPaymentDate: nextPaymentDate,
	}, nil
}

// DoListMollieMandates lists Mollie mandates for the current tenant
func (r *Resolver) DoListMollieMandates(ctx context.Context) ([]*purserpb.MollieMandate, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		ts := time.Now().AddDate(0, -1, 0)
		details := map[string]interface{}{
			"consumer_name":    "Demo User",
			"consumer_account": "NL00DEMO0000000000",
		}
		structDetails, _ := structpb.NewStruct(details)
		return []*purserpb.MollieMandate{
			{
				MollieMandateId:  "mdt_demo_123",
				MollieCustomerId: "cst_demo_123",
				Status:           "valid",
				Method:           "directdebit",
				Details:          structDetails,
				CreatedAt:        timestamppb.New(ts),
			},
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, auth.ErrUnauthenticated
	}

	resp, err := r.Clients.Purser.ListMollieMandates(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	if resp != nil && resp.Mandates != nil {
		return resp.Mandates, nil
	}

	return []*purserpb.MollieMandate{}, nil
}

// ============================================================================
// CARD TOP-UP OPERATIONS (PREPAID)
// ============================================================================

// DoCreateCardTopup creates a card-based top-up checkout session for prepaid balance
func (r *Resolver) DoCreateCardTopup(ctx context.Context, input model.CreateCardTopupInput) (*model.CardTopupResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, auth.ErrUnauthenticated
	}

	// Map GraphQL provider enum to proto
	var provider string
	switch input.Provider {
	case model.CardPaymentProviderStripe:
		provider = "stripe"
	case model.CardPaymentProviderMollie:
		provider = "mollie"
	default:
		return nil, fmt.Errorf("unsupported payment provider: %s", input.Provider)
	}

	// Purser charges the top-up in the tenant's presentment currency and
	// applies that currency's provider minimum; only the currency-independent
	// economic floor is checked here.
	if int64(input.AmountCents) < billing.ExternalCollectionFloorCents || int64(input.AmountCents) > billing.MaximumTopupCents {
		return nil, fmt.Errorf("amount_cents must be between %d and %d", billing.ExternalCollectionFloorCents, billing.MaximumTopupCents)
	}

	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic card top-up")
		now := time.Now()
		return &model.CardTopupResult{
			TopupID:     "topup_demo_" + now.Format("20060102150405"),
			CheckoutURL: "https://checkout.stripe.com/demo-topup",
			ExpiresAt:   now.Add(30 * time.Minute),
			AmountCents: input.AmountCents,
			Currency:    demo.DemoPresentmentCurrency,
			Conversion:  demo.DemoConversion(int64(input.AmountCents), now),
		}, nil
	}

	r.Logger.WithField("tenant_id", tenantID).
		WithField("amount_cents", input.AmountCents).
		WithField("provider", provider).
		Info("Creating card top-up checkout")

	// Build the gRPC request
	req := &purserpb.CreateCardTopupRequest{
		TenantId:    tenantID,
		AmountCents: int64(input.AmountCents),
		Provider:    provider,
		SuccessUrl:  input.SuccessURL,
		CancelUrl:   input.CancelURL,
	}

	// Optional billing details - proto uses optional string (pointers)
	req.BillingEmail = input.BillingEmail
	req.BillingName = input.BillingName
	req.BillingCompany = input.BillingCompany
	req.BillingVatNumber = input.BillingVatNumber

	resp, err := r.Clients.Purser.CreateCardTopup(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create top-up: %w", err)
	}

	return &model.CardTopupResult{
		TopupID:     resp.TopupId,
		CheckoutURL: resp.CheckoutUrl,
		ExpiresAt:   resp.ExpiresAt.AsTime(),
		AmountCents: int(resp.GetAmountCents()),
		Currency:    resp.GetCurrency(),
		Conversion:  resp.GetFx(),
	}, nil
}

// ============================================================================
// CRYPTO TOP-UP OPERATIONS (PREPAID - Agent Payment Method)
// ============================================================================

// demoCryptoTopup builds a per-asset synthetic crypto top-up for demo mode so
// the webapp/MCP path renders end-to-end without backend RPC.
func demoCryptoTopup(input model.CreateCryptoTopupInput) *model.CryptoTopupResult {
	now := time.Now()
	asset := input.Asset
	if asset == purserpb.CryptoAsset_CRYPTO_ASSET_UNSPECIFIED {
		asset = purserpb.CryptoAsset_CRYPTO_ASSET_ETH
	}
	var symbol, priceUSD, baseUnits, tokenAmt string
	switch asset {
	case purserpb.CryptoAsset_CRYPTO_ASSET_ETH:
		symbol, priceUSD = "ETH", "3300.00"
		// $cents/100 / 3300 ETH × 1e18 wei
		token := float64(input.AmountCents) / 100.0 / 3300.0
		tokenAmt = fmt.Sprintf("%.18f", token)
		baseUnits = fmt.Sprintf("%.0f", token*1e18)
	default:
		symbol, priceUSD = "USDC", "1.00"
		// USDC has 6 decimals; cents × 1e4 = base units
		token := float64(input.AmountCents) / 100.0
		tokenAmt = fmt.Sprintf("%.6f", token)
		baseUnits = fmt.Sprintf("%d", int64(input.AmountCents)*10_000)
	}
	return &model.CryptoTopupResult{
		TopupID:                 "topup_demo_" + now.Format("20060102150405"),
		DepositAddress:          "0x742d35cc6634c0532925a3b844bc9e7595f8ab00",
		Asset:                   asset,
		AssetSymbol:             symbol,
		ExpectedAmountCents:     input.AmountCents,
		ExpiresAt:               now.Add(24 * time.Hour),
		ExpectedAmountBaseUnits: baseUnits,
		ExpectedAmountToken:     tokenAmt,
		QuotedPriceUsd:          priceUSD,
		QuoteSource:             "chainlink",
		QuotedAt:                now,
		Network:                 "arbitrum",
		Conversion:              demo.DemoConversion(int64(input.AmountCents), now),
	}
}

// DoCreateCryptoTopup creates a crypto deposit address for prepaid balance top-up
func (r *Resolver) DoCreateCryptoTopup(ctx context.Context, input model.CreateCryptoTopupInput) (*model.CryptoTopupResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, auth.ErrUnauthenticated
	}
	if int64(input.AmountCents) < billing.CryptoTopupFloorCents || int64(input.AmountCents) > billing.MaximumTopupCents {
		return nil, fmt.Errorf("amount_cents must be between %d and %d", billing.CryptoTopupFloorCents, billing.MaximumTopupCents)
	}

	// Validate asset (already a proto enum from gqlgen)
	protoAsset := input.Asset
	if protoAsset == purserpb.CryptoAsset_CRYPTO_ASSET_UNSPECIFIED {
		return nil, fmt.Errorf("unsupported crypto asset: %s", input.Asset)
	}

	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic crypto top-up")
		return demoCryptoTopup(input), nil
	}

	r.Logger.WithField("tenant_id", tenantID).
		WithField("amount_cents", input.AmountCents).
		WithField("asset", input.Asset).
		Info("Creating crypto top-up deposit address")

	req := &purserpb.CreateCryptoTopupRequest{
		TenantId:            tenantID,
		ExpectedAmountCents: int64(input.AmountCents),
		Asset:               protoAsset,
		ClientIp:            ctxkeys.GetClientIP(ctx),
	}

	resp, err := r.Clients.Purser.CreateCryptoTopup(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create crypto top-up: %w", err)
	}

	result := &model.CryptoTopupResult{
		TopupID:                 resp.TopupId,
		DepositAddress:          resp.DepositAddress,
		Asset:                   resp.Asset, // proto enum is used directly by gqlgen
		AssetSymbol:             resp.AssetSymbol,
		ExpectedAmountCents:     int(resp.ExpectedAmountCents),
		ExpiresAt:               resp.ExpiresAt.AsTime(),
		ExpectedAmountBaseUnits: resp.ExpectedAmountBaseUnits,
		ExpectedAmountToken:     resp.ExpectedAmountToken,
		QuotedPriceUsd:          resp.QuotedPriceUsd,
		QuoteSource:             resp.QuoteSource,
		Network:                 resp.Network,
		Conversion:              resp.GetFx(),
	}
	if resp.QuotedAt != nil {
		result.QuotedAt = resp.QuotedAt.AsTime()
	}
	return result, nil
}

// DoGetCryptoTopupStatus returns the status of a crypto top-up for polling
func (r *Resolver) DoGetCryptoTopupStatus(ctx context.Context, topupID string) (*model.CryptoTopupStatus, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic crypto top-up status")
		now := time.Now()
		return &model.CryptoTopupStatus{
			ID:             topupID,
			DepositAddress: "0x742d35cc6634c0532925a3b844bc9e7595f8ab00",
			Asset:          purserpb.CryptoAsset_CRYPTO_ASSET_ETH,
			Status:         "pending",
			Confirmations:  0,
			ExpiresAt:      now.Add(23 * time.Hour),
			Conversion:     demo.DemoConversion(5000, now.Add(-time.Hour)),
		}, nil
	}

	resp, err := r.Clients.Purser.GetCryptoTopup(ctx, topupID)
	if err != nil {
		return nil, fmt.Errorf("failed to get crypto top-up status: %w", err)
	}

	result := &model.CryptoTopupStatus{
		ID:             resp.Id,
		DepositAddress: resp.DepositAddress,
		Asset:          resp.Asset, // proto enum is used directly by gqlgen
		Status:         resp.Status,
		Confirmations:  int(resp.Confirmations),
		ExpiresAt:      resp.ExpiresAt.AsTime(),
		Conversion:     resp.GetFx(),
	}

	if resp.TxHash != "" {
		result.TxHash = &resp.TxHash
	}
	if resp.ReceivedAmountBaseUnits != "" {
		base := resp.ReceivedAmountBaseUnits
		result.ReceivedAmountBaseUnits = &base
	}
	if resp.ReceivedAmountToken != "" {
		token := resp.ReceivedAmountToken
		result.ReceivedAmountToken = &token
	}
	if resp.CreditedAmountCents > 0 {
		cents := int(resp.CreditedAmountCents)
		result.CreditedAmountCents = &cents
	}
	if resp.CreditedAmountCurrency != "" {
		cc := resp.CreditedAmountCurrency
		result.CreditedAmountCurrency = &cc
	}
	if resp.QuoteSource != "" {
		qs := resp.QuoteSource
		result.QuoteSource = &qs
	}
	if resp.Network != "" {
		nw := resp.Network
		result.Network = &nw
	}
	if resp.DetectedAt != nil {
		t := resp.DetectedAt.AsTime()
		result.DetectedAt = &t
	}
	if resp.CompletedAt != nil {
		t := resp.CompletedAt.AsTime()
		result.CompletedAt = &t
	}

	return result, nil
}

// ============================================================================
// PROMOTION FLOW
// ============================================================================

// DoPromoteToPaid switches a verified wallet account from prepaid to a selected
// postpaid tier. The Free tier does not require a collection provider.
func (r *Resolver) DoPromoteToPaid(ctx context.Context, tierID string) (model.PromoteToPaidResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic promotion result")
		return &model.PromoteToPaidPayload{
			Success:            true,
			Message:            "Upgraded to postpaid billing (demo mode)",
			NewBillingModel:    "postpaid",
			CreditBalanceCents: 1000, // $10 demo credit
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return &model.ValidationError{
			Message: "Tenant context required",
			Code:    ptrStr("TENANT_REQUIRED"),
			Field:   ptrStr("tenant_id"),
		}, nil
	}
	user, userErr := r.Clients.Commodore.GetMe(ctx)
	if userErr != nil || user == nil {
		if userErr != nil {
			r.Logger.WithError(userErr).WithField("tenant_id", tenantID).Warn("Failed to verify email before postpaid promotion")
		}
		return &model.ValidationError{
			Message: "Unable to verify the account email; retry after signing in again",
			Code:    ptrStr("EMAIL_VERIFICATION_UNAVAILABLE"),
			Field:   ptrStr("email"),
		}, nil
	}
	if user.GetEmail() == "" || !user.GetIsVerified() {
		return &model.ValidationError{
			Message: "Link and verify an email address before switching from prepaid to postpaid",
			Code:    ptrStr("VERIFIED_EMAIL_REQUIRED"),
			Field:   ptrStr("email"),
		}, nil
	}

	r.Logger.WithField("tenant_id", tenantID).WithField("tier_id", tierID).Info("Processing promotion to postpaid")

	resp, err := r.Clients.Purser.PromoteToPaid(ctx, tenantID, tierID)
	if err != nil {
		r.Logger.WithError(err).WithField("tenant_id", tenantID).Log(gatewayerrors.LogLevel(err), "Failed to promote to postpaid")
		return billingMutationError(err, "Could not switch to postpaid billing", "PROMOTION_FAILED", "tier_id"), nil
	}

	return &model.PromoteToPaidPayload{
		Success:            resp.Success,
		Message:            resp.Message,
		NewBillingModel:    resp.NewBillingModel,
		CreditBalanceCents: int(resp.CreditBalanceCents),
		SubscriptionID:     resp.SubscriptionId,
	}, nil
}

// PlanChoice identifies one plan change: RequestID repeats a committed choice
// on a re-send, ExpectedVersion refuses a choice made against an older plan.
type PlanChoice struct {
	RequestID       *string
	ExpectedVersion *int
}

// DoChangeBillingTier changes a postpaid tenant's billing tier. Purser owns
// the immediate-vs-scheduled semantics and cluster-access reconciliation.
func (r *Resolver) DoChangeBillingTier(ctx context.Context, tierID string, choice PlanChoice, reviewed ...*purserpb.ConfirmFreeCancellationRequest) (model.ChangeBillingTierResult, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		now := time.Now()
		return &model.ChangeBillingTierPayload{
			Success:     true,
			Message:     "Billing tier change accepted (demo mode)",
			EffectiveAt: &now,
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return &model.ValidationError{
			Message: "Tenant context required",
			Code:    ptrStr("TENANT_REQUIRED"),
			Field:   ptrStr("tenant_id"),
		}, nil
	}
	if strings.TrimSpace(tierID) == "" {
		return &model.ValidationError{
			Message: "Billing tier is required",
			Code:    ptrStr("TIER_REQUIRED"),
			Field:   ptrStr("tier_id"),
		}, nil
	}

	// Without a caller ID, one per mutation still makes the client's own
	// transport retries repeat a committed choice.
	requestID := ""
	if choice.RequestID != nil {
		requestID = strings.TrimSpace(*choice.RequestID)
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	if len(requestID) > 128 {
		return &model.ValidationError{Message: "requestId is longer than 128 characters", Code: ptrStr("INVALID_REQUEST_ID"), Field: ptrStr("requestId")}, nil
	}
	var expectedVersion *int64
	if choice.ExpectedVersion != nil {
		v := int64(*choice.ExpectedVersion)
		expectedVersion = &v
	}

	var resp *purserpb.ChangeBillingTierResponse
	var err error
	if len(reviewed) > 0 && reviewed[0] != nil {
		req := reviewed[0]
		req.TenantId = tenantID
		req.TierId = tierID
		req.RequestId = requestID
		req.ExpectedPlanVersion = expectedVersion
		resp, err = r.Clients.Purser.ConfirmFreeCancellation(ctx, req)
	} else {
		resp, err = r.Clients.Purser.ChangeBillingTier(ctx, &purserpb.ChangeBillingTierRequest{
			TenantId: tenantID, TierId: tierID, RequestId: requestID, ExpectedPlanVersion: expectedVersion,
		})
	}
	if err != nil {
		r.Logger.WithError(err).WithField("tenant_id", tenantID).WithField("tier_id", tierID).Log(gatewayerrors.LogLevel(err), "Failed to change billing tier")
		return billingMutationError(err, "Could not change the plan", "TIER_CHANGE_FAILED", "tier_id"), nil
	}

	planVersion := int(resp.GetPlanChoiceVersion())
	payload := &model.ChangeBillingTierPayload{
		Success:           resp.GetSuccess(),
		Message:           resp.GetMessage(),
		PlanChoiceVersion: &planVersion,
	}
	if resp.GetEffectiveAt() != nil && resp.GetEffectiveAt().IsValid() {
		t := resp.GetEffectiveAt().AsTime()
		payload.EffectiveAt = &t
	}
	if appliedID := resp.GetAppliedTierId(); appliedID != "" {
		tier, tierErr := r.Clients.Purser.GetBillingTier(ctx, appliedID)
		if tierErr != nil {
			return nil, fmt.Errorf("load applied tier: %w", tierErr)
		}
		payload.AppliedTier = tier
	}
	if pendingID := resp.GetPendingTierId(); pendingID != "" {
		tier, tierErr := r.Clients.Purser.GetBillingTier(ctx, pendingID)
		if tierErr != nil {
			return nil, fmt.Errorf("load pending tier: %w", tierErr)
		}
		payload.PendingTier = tier
	}
	return payload, nil
}

// ============================================================================
// BILLING DETAILS RESOLVERS
// ============================================================================

// DoGetBillingDetails returns billing details for the current tenant
func (r *Resolver) DoGetBillingDetails(ctx context.Context) (*purserpb.BillingDetails, error) {
	if err := requireBillingScope(ctx, "billing:read"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic billing details")
		now := time.Now()
		return &purserpb.BillingDetails{
			TenantId:     "demo-tenant",
			CustomerType: "business",
			Email:        "billing@example.com",
			Company:      "Demo Company Inc.",
			VatNumber:    "DE123456789",
			Address: &purserpb.BillingAddress{
				Street:     "123 Demo Street",
				City:       "Berlin",
				State:      "",
				PostalCode: "10115",
				Country:    "DE",
			},
			IsComplete:          true,
			UpdatedAt:           timestamppb.New(now),
			PresentmentCurrency: demo.DemoPresentmentCurrency,
		}, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, fmt.Errorf("tenant_id required")
	}

	resp, err := r.Clients.Purser.GetBillingDetails(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

// DoUpdateBillingDetails updates billing details for the current tenant
func (r *Resolver) DoUpdateBillingDetails(ctx context.Context, input model.UpdateBillingDetailsInput) (*purserpb.BillingDetails, error) {
	if err := requireBillingScope(ctx, "billing:write"); err != nil {
		return nil, err
	}
	if middleware.IsDemoMode(ctx) {
		r.Logger.Debug("Demo mode: returning synthetic billing details after update")
		now := time.Now()
		details := &purserpb.BillingDetails{
			TenantId:            "demo-tenant",
			CustomerType:        "business",
			IsComplete:          false,
			UpdatedAt:           timestamppb.New(now),
			PresentmentCurrency: demo.DemoPresentmentCurrency,
		}
		if input.CustomerType != nil {
			details.CustomerType = *input.CustomerType
		}
		if input.Email != nil {
			details.Email = *input.Email
		}
		if input.Name != nil {
			details.Name = *input.Name
		}
		if input.Company != nil {
			details.Company = *input.Company
		}
		if input.VatNumber != nil {
			details.VatNumber = *input.VatNumber
		}
		if input.Address != nil {
			details.Address = &purserpb.BillingAddress{
				Street:     input.Address.Street,
				City:       input.Address.City,
				PostalCode: input.Address.PostalCode,
				Country:    input.Address.Country,
			}
			details.PresentmentCurrency = billing.PresentmentCurrencyForCountry(input.Address.Country)
			if input.Address.State != nil {
				details.Address.State = *input.Address.State
			}
		}
		if details.CustomerType == "consumer" {
			details.Company, details.VatNumber = "", ""
		}
		// Check completeness
		details.IsComplete = details.Name != "" && details.Email != "" && details.Address != nil &&
			details.Address.Street != "" && details.Address.City != "" &&
			details.Address.PostalCode != "" && details.Address.Country != ""
		return details, nil
	}

	tenantID := ctxkeys.GetTenantID(ctx)
	if tenantID == "" {
		return nil, fmt.Errorf("tenant_id required")
	}

	// Build proto request
	req := &purserpb.UpdateBillingDetailsRequest{
		TenantId:     tenantID,
		CustomerType: input.CustomerType,
	}
	if input.Email != nil {
		req.Email = input.Email
	}
	if input.Name != nil {
		req.Name = input.Name
	}
	if input.Company != nil {
		req.Company = input.Company
	}
	if input.VatNumber != nil {
		req.VatNumber = input.VatNumber
	}
	if input.Address != nil {
		req.Address = &purserpb.BillingAddress{
			Street:     input.Address.Street,
			City:       input.Address.City,
			PostalCode: input.Address.PostalCode,
			Country:    input.Address.Country,
		}
		if input.Address.State != nil {
			req.Address.State = *input.Address.State
		}
	}

	resp, err := r.Clients.Purser.UpdateBillingDetails(ctx, req)
	if err != nil {
		return nil, err
	}

	r.Logger.WithField("tenant_id", tenantID).Info("Billing details updated")
	return resp, nil
}

// ptrStr returns a pointer to the given string (local helper to avoid import conflicts)
func ptrStr(s string) *string {
	return &s
}
