package prservice

import (
	"errors"
	"fmt"
	"slices"

	"github.com/indexdata/crosslink/broker/adapter"
	"github.com/indexdata/crosslink/broker/common"
	"github.com/indexdata/crosslink/broker/ill_db"
	pr_db "github.com/indexdata/crosslink/broker/patron_request/db"
	"github.com/indexdata/crosslink/broker/patron_request/proapi"
	"github.com/indexdata/crosslink/iso18626"
)

type workflowContext struct {
	serviceType         proapi.StateModelServiceType
	requestType         proapi.StateModelRequestType
	illConfig           workflowSettings
	settingsUnavailable bool
}

type workflowSettings struct {
	AutoAcceptRetry        bool
	AutoAcceptCancellation bool
}

var workflowSettingCombinations = [...]workflowSettings{
	{},
	{AutoAcceptRetry: true},
	{AutoAcceptCancellation: true},
	{AutoAcceptRetry: true, AutoAcceptCancellation: true},
}

func validateWorkflowCondition(label string, condition *proapi.AppliesTo) error {
	if condition.ServiceTypes == nil && condition.RequestTypes == nil && condition.IllConfig == nil {
		return fmt.Errorf("%s must specify at least one criterion", label)
	}
	if condition.RequestTypes != nil && len(condition.RequestTypes) == 0 {
		return fmt.Errorf("%s.requestTypes must not be empty", label)
	}
	seen := make(map[proapi.StateModelRequestType]struct{})
	for _, requestType := range condition.RequestTypes {
		if !requestType.Valid() {
			return fmt.Errorf("%s.requestTypes contains unsupported request type %q", label, requestType)
		}
		if _, duplicate := seen[requestType]; duplicate {
			return fmt.Errorf("%s.requestTypes contains duplicate request type %q", label, requestType)
		}
		seen[requestType] = struct{}{}
	}
	if config := condition.IllConfig; config != nil && config.AutoAcceptRetry == nil && config.AutoAcceptCancellation == nil {
		return fmt.Errorf("%s.illConfig must specify at least one workflow setting", label)
	}
	return nil
}

func (c workflowContext) matches(condition *proapi.AppliesTo) bool {
	return condition == nil ||
		(c.matchesRequest(condition) &&
			(!c.settingsUnavailable || condition.IllConfig == nil) &&
			c.illConfig.matches(condition.IllConfig))
}

func (c workflowContext) matchesRequest(condition *proapi.AppliesTo) bool {
	return condition == nil || (matchesServiceType(condition.ServiceTypes, c.serviceType) &&
		(condition.RequestTypes == nil || slices.Contains(condition.RequestTypes, c.requestType)))
}

func (c workflowSettings) matches(condition *proapi.WorkflowIllConfigCondition) bool {
	return condition == nil ||
		((condition.AutoAcceptRetry == nil || *condition.AutoAcceptRetry == c.AutoAcceptRetry) &&
			(condition.AutoAcceptCancellation == nil || *condition.AutoAcceptCancellation == c.AutoAcceptCancellation))
}

func matchesServiceType(types []proapi.StateModelServiceType, serviceType proapi.StateModelServiceType) bool {
	return types == nil || slices.Contains(types, serviceType)
}

func workflowServiceType(request iso18626.Request) proapi.StateModelServiceType {
	if request.ServiceInfo == nil {
		return proapi.Loan
	}
	return proapi.StateModelServiceType(request.ServiceInfo.ServiceType)
}

func workflowRequestType(request iso18626.Request) proapi.StateModelRequestType {
	if request.ServiceInfo != nil && request.ServiceInfo.RequestType != nil {
		return proapi.StateModelRequestType(*request.ServiceInfo.RequestType)
	}
	return proapi.StateModelRequestType(iso18626.TypeRequestTypeNew)
}

// WorkflowPeerCache resolves the local peer with the existing Directory cache policy.
type WorkflowPeerCache interface {
	GetCachedPeersBySymbols(common.ExtendedContext, []string, adapter.DirectoryLookupAdapter) ([]ill_db.Peer, string, error)
}

type workflowSettingsLookup func(common.ExtendedContext, pr_db.PatronRequest) (workflowSettings, error)

func cachedWorkflowSettings(cache WorkflowPeerCache, directory adapter.DirectoryLookupAdapter) workflowSettingsLookup {
	return func(ctx common.ExtendedContext, pr pr_db.PatronRequest) (workflowSettings, error) {
		var settings workflowSettings
		symbol := pr.RequesterSymbol
		if pr.Side == SideLending {
			symbol = pr.SupplierSymbol
		}
		if !symbol.Valid || symbol.String == "" {
			return settings, nil
		}
		peers, _, err := cache.GetCachedPeersBySymbols(ctx, []string{symbol.String}, directory)
		if err != nil && len(peers) == 0 && !errors.Is(err, ill_db.ErrDirectoryEntryNotFound) {
			return settings, fmt.Errorf("resolve workflow ILL settings: %w", err)
		}
		if len(peers) == 0 || peers[0].CustomData.IllConfig == nil {
			return settings, nil
		}

		config := peers[0].CustomData.IllConfig
		return workflowSettings{
			AutoAcceptRetry:        config.AutoAcceptRetry != nil && *config.AutoAcceptRetry,
			AutoAcceptCancellation: config.AutoAcceptCancellation != nil && *config.AutoAcceptCancellation,
		}, nil
	}
}
