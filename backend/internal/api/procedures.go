package api

import (
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Public RPC procedures that do not require a Bearer access token (Dev Plan §2.2).
var publicProcedures = map[string]struct{}{
	guildhallv1connect.AuthServiceStartFeishuLoginProcedure: {},
	guildhallv1connect.AuthServiceCompleteLoginProcedure:    {},
	guildhallv1connect.AuthServiceRefreshProcedure:          {},
	guildhallv1connect.AuthServicePairWallProcedure:         {},
}

// Privacy-gate exempt member RPC procedures (Dev Plan §2.2 step 8).
// All AuthService.* procedures and WallService.* are also exempt.
var privacyExemptProcedures = map[string]struct{}{
	guildhallv1connect.MeServiceGetMeProcedure:            {},
	guildhallv1connect.MeServiceGetPrivacyNoticeProcedure: {},
	guildhallv1connect.MeServiceAckPrivacyNoticeProcedure: {},
}

// The seven mobile and H5 emergency actions (R36, Dev Plan §2.2 step 9, Master Plan C1).
var emergencyProcedures = map[string]struct{}{
	guildhallv1connect.AdminServiceAckAlertProcedure:        {},
	guildhallv1connect.AdminServiceAssignAlertProcedure:     {},
	guildhallv1connect.BuildServicePauseQueueProcedure:      {},
	guildhallv1connect.BuildServiceResumeQueueProcedure:     {},
	guildhallv1connect.AdminServiceRunHeavyJobsNowProcedure: {},
	guildhallv1connect.AdminServiceDrainBuildNodeProcedure:  {},
	guildhallv1connect.AdminServiceKillSwitchProcedure:      {},
}

// Procedures allowed on mobile/H5 with re-authentication (the 7 emergency actions + AcceptOwnershipTransfer,
// per members.proto and Master Plan C1; two-person ConfirmTwoPersonAction stays desktop-only per R30).
var mobileReauthAllowedProcedures = map[string]struct{}{
	guildhallv1connect.AdminServiceAckAlertProcedure:                {},
	guildhallv1connect.AdminServiceAssignAlertProcedure:             {},
	guildhallv1connect.BuildServicePauseQueueProcedure:              {},
	guildhallv1connect.BuildServiceResumeQueueProcedure:             {},
	guildhallv1connect.AdminServiceRunHeavyJobsNowProcedure:         {},
	guildhallv1connect.AdminServiceDrainBuildNodeProcedure:          {},
	guildhallv1connect.AdminServiceKillSwitchProcedure:              {},
	guildhallv1connect.AdminServiceAcceptOwnershipTransferProcedure: {},
}

// Heavy query procedures admitted through the hub-wide heavy-query semaphore (Master Plan C1).
var heavyQueryProcedures = map[string]struct{}{
	guildhallv1connect.SearchServiceSearchProcedure:        {},
	guildhallv1connect.AdminServiceQueryAuditProcedure:     {},
	guildhallv1connect.AdminServiceExportAuditProcedure:    {},
	guildhallv1connect.LedgerServiceExportLedgerProcedure:  {},
	guildhallv1connect.LedgerServiceGetTeamLedgerProcedure: {},
	guildhallv1connect.TeamServiceGetDrilldownProcedure:    {},
}

// Procedures subject to the 6-per-10-min per-member test/check rate limit (Master Plan C1).
var testCheckProcedures = map[string]struct{}{
	guildhallv1connect.AdminServiceTestProviderAccountProcedure:     {},
	guildhallv1connect.AdminServiceTestArchiveRemoteProcedure:       {},
	guildhallv1connect.AdminServiceTestBackupTargetProcedure:        {},
	guildhallv1connect.AdminServiceRunBackupTestProcedure:           {},
	guildhallv1connect.AdminServiceRunRestoreTestProcedure:          {},
	guildhallv1connect.AdminServiceTestCloudRunnerProcedure:         {},
	guildhallv1connect.SigningServiceCheckDeveloperAccountProcedure: {},
	guildhallv1connect.SigningServiceTestWindowsSigningProcedure:    {},
	guildhallv1connect.SigningServiceTestDevinfoRemoteProcedure:     {},
	guildhallv1connect.AutomationServiceTestRunProcedure:            {},
}

// Synchronous Test/Check procedures with a 90 s unary deadline (Dev Plan §2.3.1).
var syncTestCheckProcedures = map[string]struct{}{
	guildhallv1connect.AdminServiceTestProviderAccountProcedure:     {},
	guildhallv1connect.AdminServiceTestArchiveRemoteProcedure:       {},
	guildhallv1connect.AdminServiceTestBackupTargetProcedure:        {},
	guildhallv1connect.SigningServiceCheckDeveloperAccountProcedure: {},
	guildhallv1connect.SigningServiceTestWindowsSigningProcedure:    {},
	guildhallv1connect.SigningServiceTestDevinfoRemoteProcedure:     {},
}

// Export/log-range procedures with a 60 s unary deadline (Master Plan C1).
var longExportProcedures = map[string]struct{}{
	guildhallv1connect.AdminServiceExportAuditProcedure:   {},
	guildhallv1connect.LedgerServiceExportLedgerProcedure: {},
	guildhallv1connect.BuildServiceGetJobLogProcedure:     {},
}

// IsPublicProcedure reports whether procedure skips Bearer authentication.
func IsPublicProcedure(procedure string) bool {
	_, ok := publicProcedures[procedure]
	return ok
}

// IsWallProcedure reports whether procedure belongs to WallService (wall token only).
func IsWallProcedure(procedure string) bool {
	return strings.HasPrefix(procedure, "/"+guildhallv1connect.WallServiceName+"/")
}

// IsPrivacyExemptProcedure reports whether procedure bypasses the privacy-notice ack gate (§2.2 step 8).
func IsPrivacyExemptProcedure(procedure string) bool {
	if strings.HasPrefix(procedure, "/"+guildhallv1connect.AuthServiceName+"/") {
		return true
	}
	if IsWallProcedure(procedure) {
		return true
	}
	_, ok := privacyExemptProcedures[procedure]
	return ok
}

// IsMobileOrH5Client reports whether kind is a mobile or H5 client subject to R36 emergency/desktop rules.
func IsMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}

// IsEmergencyAction reports whether procedure is one of the seven R36 emergency actions.
func IsEmergencyAction(procedure string) bool {
	_, ok := emergencyProcedures[procedure]
	return ok
}

// RequiresReauthOnMobileOrH5 reports whether procedure requires mobile/H5 re-authentication proof.
func RequiresReauthOnMobileOrH5(procedure string) bool {
	_, ok := mobileReauthAllowedProcedures[procedure]
	return ok
}

// IsHeavyQuery reports whether procedure must acquire the heavy-query admission semaphore.
func IsHeavyQuery(procedure string) bool {
	_, ok := heavyQueryProcedures[procedure]
	return ok
}

// IsTestOrCheckProcedure reports whether procedure counts against the per-member test/check rate limit.
func IsTestOrCheckProcedure(procedure string) bool {
	_, ok := testCheckProcedures[procedure]
	return ok
}

// IsSyncTestOrCheckProcedure reports whether procedure receives the 90 s Test/Check deadline.
func IsSyncTestOrCheckProcedure(procedure string) bool {
	_, ok := syncTestCheckProcedures[procedure]
	return ok
}

// IsLongExportProcedure reports whether procedure receives the 60 s export/log deadline.
func IsLongExportProcedure(procedure string) bool {
	_, ok := longExportProcedures[procedure]
	return ok
}

// IsReadMethodName reports whether the RPC method name (after the last '/') is a read-only query.
func IsReadMethodName(procedure string) bool {
	method := procedureMethodName(procedure)
	for _, prefix := range []string{"Get", "List", "Query", "Search", "Export"} {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	return false
}

// IsDesktopOnlyMutation reports whether procedure (and decoded reqMsg, for SettingsService.UpdateSettings)
// is an admin-grade mutation refused with permission_denied/desktop_required on mobile and H5 clients
// (R36, Master Plan C1).
func IsDesktopOnlyMutation(procedure string, reqMsg proto.Message) bool {
	if RequiresReauthOnMobileOrH5(procedure) {
		return false
	}
	if IsReadMethodName(procedure) {
		return false
	}
	switch {
	case strings.HasPrefix(procedure, "/"+guildhallv1connect.AdminServiceName+"/"):
		return true
	case strings.HasPrefix(procedure, "/"+guildhallv1connect.SigningServiceName+"/"):
		return true
	case procedure == guildhallv1connect.SetupServiceCompleteStepProcedure:
		return true
	case procedure == guildhallv1connect.SettingsServiceUpdateSettingsProcedure:
		if req, ok := reqMsg.(*v1.UpdateSettingsRequest); ok {
			return req.GetScope() == v1.SettingScope_SETTING_SCOPE_HUB
		}
		return false
	default:
		return false
	}
}

func procedureMethodName(procedure string) string {
	if idx := strings.LastIndex(procedure, "/"); idx >= 0 && idx+1 < len(procedure) {
		return procedure[idx+1:]
	}
	return procedure
}
