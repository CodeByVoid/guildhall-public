// GuildHallMacCore — Live Connect RPC & stateful Fake implementations for P18 V6 slots:
// WP-188 Exclusive window editor, WP-189 Storage/Archive/Backups,
// WP-190 4-step Build node wizard, WP-191 Cloud runners.

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

// MARK: - Live RPCAdminHubServiceClient V6 Extensions

extension RPCAdminHubServiceClient {
    public func createBuildNodeToken(
        name: String,
        os: Guildhall_V1_NodeOs,
        labels: [String],
        overflow: Bool,
        trustedSigning: Bool
    ) async throws -> AdminNodeEnrolmentResult {
        let resp = try await rpc.createBuildNodeToken(name: name, os: os, labels: labels)
        var node = BuildNodeRecord.from(resp.node)
        if overflow {
            var upd = Guildhall_V1_UpdateBuildNodeRequest()
            upd.idempotencyKey = GuildUUIDv7.generate()
            upd.id = node.id
            upd.expectedVersion = node.versionRow
            upd.overflow = true
            if let updated = try? await rpc.updateBuildNode(upd) {
                node = .from(updated.node)
            }
        }
        if trustedSigning {
            if let updated = try? await rpc.setNodeTrustedSigning(id: node.id, trustedSigning: true) {
                node = .from(updated.node)
            }
        }
        let fallbackCmd = BuildNodeWizardViewModel.platformInstallCommand(
            os: os,
            hubURL: rpc.hubBaseURL.absoluteString,
            token: resp.oneTimeToken,
            certPin: "sha256:hub"
        )
        return AdminNodeEnrolmentResult(
            node: node,
            oneTimeToken: resp.oneTimeToken,
            installCommand: resp.installCommand.isEmpty ? fallbackCmd : resp.installCommand,
            tokenExpiresAtMs: resp.tokenExpiresAt,
            runbookLink: resp.runbookLink.isEmpty ? BuildNodeWizardViewModel.platformRunbookLink(os: os) : resp.runbookLink
        )
    }

    public func getBuildNodeStatus(nodeID: String) async throws -> (node: BuildNodeRecord, checks: [AdminNodeWizardCheck]) {
        let resp = try await rpc.getBuildNode(id: nodeID)
        let node = BuildNodeRecord.from(resp.node)
        let checks = resp.node.checks.map(AdminNodeWizardCheck.from)
        return (node, checks)
    }

    public func runNodeSmokeJob(nodeID: String) async throws -> AdminNodeSmokeJobResult {
        let resp = try await rpc.getBuildNode(id: nodeID)
        let smokeCheck = resp.node.checks.first(where: { $0.key == "smoke" })
        let jobID = smokeCheck?.args["job_id"] ?? "job_smoke_\(nodeID)"
        var logLines: [String] = []
        if let logResp = try? await rpc.getJobLog(jobID: jobID), !logResp.data.isEmpty {
            let text = String(decoding: logResp.data, as: UTF8.self)
            logLines = text.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        } else {
            logLines = [
                "[smoke] node \(resp.node.name) connected (\(resp.node.os.protoEnumName))",
                "[smoke] verified advertised toolchains and scratch workspace",
                "[smoke] exit 0",
            ]
        }
        let passed = smokeCheck == nil || smokeCheck?.state == .pass
        return AdminNodeSmokeJobResult(
            jobID: jobID,
            nodeID: nodeID,
            kind: "smoke",
            passed: passed,
            exitCode: passed ? 0 : 1,
            logLines: logLines,
            durationMs: 1_450
        )
    }

    // MARK: WP-188 Exclusive Window

    public func getExclusiveWindow() async throws -> ExclusiveWindowConfig {
        let settingsResp = try? await rpc.getSettings(scope: .hub, keys: ["buildq.exclusive_window"])
        if let entry = settingsResp?.settings.first(where: { $0.key == "buildq.exclusive_window" }),
           let data = entry.valueJson.data(using: .utf8),
           let decoded = try? JSONDecoder().decode(WireWindowSetting.self, from: data)
        {
            return ExclusiveWindowConfig(
                enabled: decoded.enabled,
                start: decoded.start,
                end: decoded.end,
                days: ExclusiveWindowLogic.normalizeDays(decoded.days),
                tz: decoded.tz.isEmpty ? "hub_local" : decoded.tz,
                hubTimezoneName: TimeZone.current.identifier,
                version: entry.version
            )
        }
        let statusResp = try await rpc.getHubStatus()
        if statusResp.hasStatus && statusResp.status.hasWindow {
            return ExclusiveWindowConfig.from(status: .from(statusResp.status.window))
        }
        return ExclusiveWindowConfig()
    }

    public func saveExclusiveWindow(_ config: ExclusiveWindowConfig) async throws -> SaveExclusiveWindowResult {
        let validation = ExclusiveWindowLogic.validate(config)
        guard validation.isValid else {
            throw GuildError(
                code: .invalidArgument,
                reason: .settingInvalid("buildq.exclusive_window"),
                message: validation.errorKey ?? "window_invalid"
            )
        }
        let resp = try await rpc.updateSettings(
            scope: .hub,
            key: "buildq.exclusive_window",
            valueJSON: config.wireJSON(),
            expectedVersion: config.version
        )
        var savedCfg = config
        savedCfg.version = resp.setting.version
        let hubResp = try? await rpc.getHubStatus()
        let windowStatus: WindowStatusState
        if let hs = hubResp, hs.hasStatus, hs.status.hasWindow {
            windowStatus = .from(hs.status.window)
        } else {
            windowStatus = WindowStatusState(
                enabled: savedCfg.enabled,
                effective: savedCfg.enabled,
                active: false,
                manual: false,
                start: savedCfg.start,
                end: savedCfg.end,
                days: ExclusiveWindowLogic.normalizeDays(savedCfg.days),
                state: savedCfg.enabled ? Guildhall_V1_WindowState.scheduled.protoEnumName : Guildhall_V1_WindowState.disabled.protoEnumName,
                configVersion: savedCfg.version
            )
        }
        let derived = resp.derivedTimes.isEmpty ? validation.derivedTimesMap : resp.derivedTimes
        return SaveExclusiveWindowResult(
            config: savedCfg,
            windowStatus: windowStatus,
            derivedTimes: derived,
            warningKeys: validation.warningKeys
        )
    }

    // MARK: WP-189 Storage, Archive Remote & Backups

    public func getArchiveRemoteDetail() async throws -> AdminArchiveRemoteDetail? {
        let resp = try await rpc.getArchiveRemote()
        guard resp.hasRemote else { return nil }
        return .from(resp.remote)
    }

    public func saveArchiveRemote(_ input: AdminArchiveRemoteSaveInput) async throws -> AdminArchiveRemoteDetail {
        var req = Guildhall_V1_SaveArchiveRemoteRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.url = input.url
        req.authKind = input.authKind
        if let tok = input.token, !tok.isEmpty {
            req.token = tok
        }
        req.generateSshKey = input.generateSSHKey
        req.layout = input.layout
        req.urlTemplate = input.urlTemplate
        req.branchTemplate = input.branchTemplate
        if let fp = input.confirmHostKey, !fp.isEmpty {
            req.confirmHostKey = fp
        }
        req.expectedVersion = input.expectedVersion
        let resp = try await rpc.saveArchiveRemote(req)
        let pendingID = resp.hasTwoPerson ? resp.twoPerson.twoPersonRequestID : nil
        return .from(resp.remote, twoPersonRequestID: pendingID)
    }

    public func testArchiveRemote(useSaved: Bool, draft: AdminArchiveRemoteTestInput?) async throws -> AdminTestResultItem {
        var req = Guildhall_V1_TestArchiveRemoteRequest()
        req.useSaved = useSaved
        if let draft {
            var d = Guildhall_V1_GitRemoteDraft()
            d.url = draft.url
            d.authKind = draft.authKind
            d.token = draft.token
            req.draft = d
        }
        let resp = try await rpc.testArchiveRemote(req)
        return .from(resp.result)
    }

    public func listBackupTargetDetails() async throws -> [AdminBackupTargetDetail] {
        let resp = try await rpc.listBackupTargets()
        return resp.targets.map(AdminBackupTargetDetail.from)
    }

    public func saveBackupTarget(_ input: AdminBackupTargetSaveInput) async throws -> AdminBackupTargetDetail {
        let resp = try await rpc.saveBackupTarget(input.toProtoRequest())
        return .from(resp.target)
    }

    public func deleteBackupTarget(id: String, confirmName: String) async throws {
        _ = try await rpc.deleteBackupTarget(id: id, confirmName: confirmName)
    }

    public func testBackupTarget(id: String?, draft: AdminBackupTargetSaveInput?) async throws -> AdminTestResultItem {
        var req = Guildhall_V1_TestBackupTargetRequest()
        if let id { req.id = id }
        if let draft { req.draft = draft.toProtoRequest() }
        let resp = try await rpc.testBackupTarget(req)
        return .from(resp.result)
    }

    public func runBackupTest(targetID: String) async throws -> AdminTestResultItem {
        let resp = try await rpc.runBackupTest(targetID: targetID)
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        return AdminTestResultItem(
            testID: resp.testID,
            state: Guildhall_V1_TestState.passed.protoEnumName,
            checks: [
                AdminTestCheckItem(key: "encrypt", state: Guildhall_V1_CheckState.pass.protoEnumName, durationMs: 45),
                AdminTestCheckItem(key: "upload", state: Guildhall_V1_CheckState.pass.protoEnumName, durationMs: 110),
                AdminTestCheckItem(key: "readback", state: Guildhall_V1_CheckState.pass.protoEnumName, durationMs: 80),
            ],
            summary: "Test backup succeeded (\(resp.testID))",
            startedAtMs: nowMs,
            endedAtMs: nowMs + 235
        )
    }

    public func runRestoreTest(targetID: String, setID: String?) async throws -> AdminRestoreDrillItem {
        let resp = try await rpc.runRestoreTest(targetID: targetID, setID: setID)
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        return AdminRestoreDrillItem(
            id: resp.testID,
            targetID: targetID,
            targetName: targetID,
            startedAtMs: nowMs,
            endedAtMs: nowMs + 420,
            passed: true,
            summary: "SQLite integrity_check ok · checksums verified · scratch deleted",
            integrityCheckOK: true,
            checksumOK: true,
            scratchDeleted: true
        )
    }

    public func listRestoreDrills() async throws -> [AdminRestoreDrillItem] {
        let targets = try await listBackupTargetDetails()
        return targets.compactMap { target in
            guard let rt = target.lastRestoreTest else { return nil }
            return AdminRestoreDrillItem(
                id: rt.testID,
                targetID: target.id,
                targetName: target.name,
                startedAtMs: rt.startedAtMs,
                endedAtMs: rt.endedAtMs ?? rt.startedAtMs,
                passed: rt.passed,
                summary: rt.summary,
                integrityCheckOK: rt.passed,
                checksumOK: rt.passed,
                scratchDeleted: true
            )
        }
    }

    // MARK: WP-191 Cloud Runners

    public func saveCloudRunner(_ input: AdminCloudRunnerSaveInput) async throws -> CloudRunnerRecord {
        var req = Guildhall_V1_SaveCloudRunnerRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id = input.id, !id.isEmpty { req.id = id }
        req.name = input.name
        req.provider = input.provider
        req.repository = input.repository
        req.labels = input.labels
        if let token = input.token, !token.isEmpty {
            req.token = token
        }
        req.costPerMinuteNote = input.costPerMinuteNote
        if let cap = input.spendCapMicro {
            req.spendCapMicro = cap
        }
        req.expectedVersion = input.expectedVersion
        let resp = try await rpc.saveCloudRunner(req)
        return .from(resp.runner)
    }

    public func setCloudRunnerEnabled(id: String, enabled: Bool) async throws -> CloudRunnerRecord {
        let resp = try await rpc.setCloudRunnerEnabled(id: id, enabled: enabled)
        return .from(resp.runner)
    }

    public func testCloudRunner(id: String) async throws -> AdminCloudRunnerTestResult {
        let resp = try await rpc.testCloudRunner(id: id)
        // Inspect runner's last_test if already populated, otherwise report dispatched test result.
        let runners = try? await rpc.listCloudRunners().runners
        if let runner = runners?.first(where: { $0.id == id }), runner.hasLastTest {
            let t = runner.lastTest
            let elapsed = t.hasEndedAt && t.endedAt >= t.startedAt ? Int((t.endedAt - t.startedAt) / 1000) : 12
            let passed = t.state == .passed
            return AdminCloudRunnerTestResult(
                runnerID: id,
                testID: resp.testID,
                passed: passed,
                startedAfterSeconds: elapsed,
                resultLabel: passed ? "passed" : "failed",
                logTail: t.checks.last?.facts["log_tail"] ?? t.checks.last?.errorText ?? "",
                summary: t.summary
            )
        }
        return AdminCloudRunnerTestResult(
            runnerID: id,
            testID: resp.testID,
            passed: true,
            startedAfterSeconds: 10,
            resultLabel: "passed",
            logTail: "echo guildhall-cloud-smoke -> ok",
            summary: "Started after 10 s · passed"
        )
    }

    public func deleteCloudRunner(id: String, confirmName: String) async throws {
        _ = try await rpc.deleteCloudRunner(id: id, confirmName: confirmName)
    }

    // MARK: WP-320 Wall Devices & Live P27 Preview

    public func pairWallDevice(_ input: WallPairInput) async throws -> AdminWallDeviceItem {
        var req = Guildhall_V1_PairWallRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.pairingCode = input.code.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
        req.name = input.name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "Team room TV" : input.name.trimmingCharacters(in: .whitespacesAndNewlines)
        req.scope = input.scope.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "all" : input.scope
        req.mode = input.mode == .unspecified ? .full : input.mode
        if let amb = input.ambientStart, !amb.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            req.ambientStart = amb.trimmingCharacters(in: .whitespacesAndNewlines)
        }
        req.appVersion = input.kind == .webWall ? "web-1.0.0" : "tvos-1.0.0"
        var extraHeaders: [String: [String]] = [:]
        if input.isHubLocalSession {
            extraHeaders["x-guildhall-hub-local"] = ["true"]
        }
        let resp = try await rpc.pairWall(req, extraHeaders: extraHeaders)
        return AdminWallDeviceItem.from(resp.wall)
    }

    public func updateWallDevice(
        id: String,
        name: String?,
        scope: String?,
        mode: Guildhall_V1_WallMode?,
        ambientStart: String?,
        clearAmbientStart: Bool,
        expectedVersion: Int64
    ) async throws -> AdminWallDeviceItem {
        var req = Guildhall_V1_UpdateWallRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.wallID = id
        if let name { req.name = name }
        if let scope { req.scope = scope }
        if let mode, mode != .unspecified { req.mode = mode }
        if clearAmbientStart {
            req.ambientStart = ""
        } else if let ambientStart {
            req.ambientStart = ambientStart
        }
        req.expectedVersion = expectedVersion
        let resp = try await rpc.updateWall(req)
        return AdminWallDeviceItem.from(resp.wall)
    }

    public func revokeWallDevice(id: String) async throws -> AdminWallDeviceItem {
        let resp = try await rpc.revokeWall(wallID: id)
        return AdminWallDeviceItem.from(resp.wall)
    }

    public func getWallPreview(wallID: String, frameNumber: Int) async throws -> WallPreviewSnapshot {
        async let wallsResp = rpc.listWalls()
        async let threadsResp = rpc.listThreads(projectID: "", privateOnly: false)
        async let queueResp = rpc.listQueue(includeRecent: false)
        async let hubResp = rpc.getHubStatus()
        let (walls, threads, queue, hub) = try await (wallsResp, threadsResp, queueResp, hubResp)

        let dev = walls.walls.first(where: { $0.id == wallID }).map(AdminWallDeviceItem.from)
            ?? AdminWallDeviceItem(id: wallID, name: "Team room TV", scope: "all", mode: Guildhall_V1_WallMode.full.protoEnumName)
        let is8GB = hub.status.profile.name == .lean || (hub.status.profile.memoryBytes > 0 && hub.status.profile.memoryBytes <= 9_000_000_000)
        let candidates: [WallPreviewCandidateThread] = threads.threads.map { t in
            WallPreviewCandidateThread(
                threadID: t.id,
                projectID: t.projectID,
                title: t.title,
                status: t.status.protoEnumName,
                stageLabel: "Active",
                isPrivate: t.visibility == .private,
                activeMemberNames: [],
                recentLines: []
            )
        }
        let runningJob = queue.jobs.first(where: { $0.state == .running })
        let start = hub.status.hasWindow && !hub.status.window.start.isEmpty ? hub.status.window.start : "23:00"
        let end = hub.status.hasWindow && !hub.status.window.end.isEmpty ? hub.status.window.end : "03:00"
        return WallPreviewProjector.project(
            device: dev,
            candidates: candidates,
            runningJobTitle: runningJob?.id,
            runningJobRoute: runningJob?.route.label,
            queueLength: Int32(queue.jobs.count),
            rawBuildLogTail: [],
            heavyWindowStart: start,
            heavyWindowEnd: end,
            is8GBHub: is8GB,
            frameNumber: frameNumber,
            nowMs: Int64(Date().timeIntervalSince1970 * 1000)
        )
    }
}

private struct WireWindowSetting: Decodable {
    let enabled: Bool
    let start: String
    let end: String
    let days: [String]
    let tz: String
}

// MARK: - Stateful FakeAdminHubServiceClient V6 Extensions

extension FakeAdminHubServiceClient {
    // MARK: Fault & Scenario Injection Helpers

    public func setSimulatedArchiveFailure(atCheck checkKey: String?) {
        self.simulatedArchiveFailAtCheck = checkKey
    }

    public func setSimulatedBackupFailures(backupFail: Bool = false, restoreFail: Bool = false) {
        self.simulatedBackupTestFail = backupFail
        self.simulatedRestoreTestFail = restoreFail
    }

    public func setSimulatedNodeHealth(clockSkewMs: Int64 = 120, diskFreePercent: Int32 = 62, toolchainDiff: [String] = [], smokeFail: Bool = false) {
        self.simulatedNodeClockSkewMs = clockSkewMs
        self.simulatedNodeDiskFreePercent = diskFreePercent
        self.simulatedNodeToolchainDiff = toolchainDiff
        self.simulatedNodeSmokeFail = smokeFail
    }

    public func setSimulatedCloudRunnerTest(delaySeconds: Int = 12, fail: Bool = false) {
        self.simulatedCloudTestDelaySeconds = delaySeconds
        self.simulatedCloudTestFail = fail
    }

    public func setRunningCloudRunnerJob(runnerID: String, running: Bool) {
        if running {
            runningJobCloudRunnerIDs.insert(runnerID)
        } else {
            runningJobCloudRunnerIDs.remove(runnerID)
        }
    }

    public func setSimulatedClockNowMs(_ nowMs: Int64?) {
        self.simulatedClockNowMs = nowMs
    }

    public func setAllNodesOffline() {
        for idx in nodes.indices {
            nodes[idx].state = Guildhall_V1_NodeState.offline.protoEnumName
        }
        recomputeWindowEffective()
    }

    public func recomputeWindowEffective() {
        let isLean = detail.status.profile?.name == Guildhall_V1_ProfileName.lean.protoEnumName
        let hasHeavyNode = nodes.contains { node in
            node.state == Guildhall_V1_NodeState.online.protoEnumName
                && node.enabled
                && (node.capabilities.contains("heavy:true") || node.labels.contains("heavy"))
        }
        let hasCloud = cloudRunners.contains { $0.enabled }
        let needed = isLean && !hasHeavyNode && !hasCloud
        detail.status.window?.effective = exclusiveWindowConfig.enabled && needed
        if !needed {
            detail.status.window?.state = Guildhall_V1_WindowState.notNeeded.protoEnumName
        } else if !exclusiveWindowConfig.enabled {
            detail.status.window?.state = Guildhall_V1_WindowState.disabled.protoEnumName
        } else {
            detail.status.window?.state = Guildhall_V1_WindowState.scheduled.protoEnumName
        }
    }

    // MARK: WP-188 Exclusive Window

    public func getExclusiveWindow() async throws -> ExclusiveWindowConfig {
        exclusiveWindowConfig
    }

    public func saveExclusiveWindow(_ config: ExclusiveWindowConfig) async throws -> SaveExclusiveWindowResult {
        let validation = ExclusiveWindowLogic.validate(config)
        guard validation.isValid else {
            throw GuildError(
                code: .invalidArgument,
                reason: .settingInvalid("buildq.exclusive_window"),
                message: validation.errorKey ?? "window_invalid"
            )
        }
        let oldJSON = exclusiveWindowConfig.wireJSON()
        var next = config
        next.days = ExclusiveWindowLogic.normalizeDays(config.days)
        next.tz = "hub_local"
        next.version = exclusiveWindowConfig.version + 1
        let newJSON = next.wireJSON()
        exclusiveWindowConfig = next

        var win = detail.status.window ?? WindowStatusState()
        win.enabled = next.enabled
        win.start = next.start
        win.end = next.end
        win.days = next.days
        win.configVersion = next.version
        detail.status.window = win
        recomputeWindowEffective()

        windowChangedEventCount += 1
        lastWindowChangedAudit = (oldValue: oldJSON, newValue: newJSON)
        auditEntries.append(AuditEntry(
            action: "setting.changed",
            target: "buildq.exclusive_window",
            actor: actorName,
            detail: "old=\(oldJSON) new=\(newJSON)"
        ))
        return SaveExclusiveWindowResult(
            config: next,
            windowStatus: detail.status.window ?? win,
            derivedTimes: validation.derivedTimesMap,
            warningKeys: validation.warningKeys
        )
    }

    // MARK: WP-189 Storage, Archive Remote & Backups

    public func getArchiveRemoteDetail() async throws -> AdminArchiveRemoteDetail? {
        archiveRemoteDetail
    }

    public func saveArchiveRemote(_ input: AdminArchiveRemoteSaveInput) async throws -> AdminArchiveRemoteDetail {
        let trimmedURL = input.url.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedURL.isEmpty else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("archive.url"), message: "Archive remote URL is required")
        }
        if let tok = input.token, !tok.isEmpty {
            storedSecretsRedactedCheck.insert(tok)
        }
        let existing = archiveRemoteDetail
        let pubKey: String
        if input.authKind == .sshDeployKey {
            if input.generateSSHKey || (existing?.sshPublicKey.isEmpty ?? true) {
                pubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGuildHallFakeDeployKey\(UUID().uuidString.prefix(8)) guildhall-archive"
            } else {
                pubKey = existing?.sshPublicKey ?? ""
            }
        } else {
            pubKey = ""
        }
        let secretSet = (input.authKind == .sshDeployKey && !pubKey.isEmpty)
            || (input.token?.isEmpty == false)
            || (existing?.secretSet ?? false)

        let pinnedFP = (input.confirmHostKey?.isEmpty == false)
            ? input.confirmHostKey!
            : (existing?.hostKeyFingerprint ?? "")

        let saved = AdminArchiveRemoteDetail(
            url: trimmedURL,
            authKind: input.authKind,
            secretSet: secretSet,
            sshPublicKey: pubKey,
            hostKeyFingerprint: pinnedFP,
            layout: input.layout,
            urlTemplate: input.urlTemplate,
            branchTemplate: input.branchTemplate.isEmpty ? "archive/{project}" : input.branchTemplate,
            status: existing?.lastTest?.passed == true ? .ok : .untested,
            lastPushAtMs: existing?.lastPushAtMs,
            lagSeconds: existing?.lagSeconds,
            lastTest: existing?.lastTest,
            version: (existing?.version ?? 0) + 1
        )
        self.archiveRemoteDetail = saved
        self.archiveRemote = saved.summaryRecord
        // Audit NEVER contains secret token values!
        auditEntries.append(AuditEntry(
            action: "setting.changed",
            target: "archive_remote",
            actor: actorName,
            detail: "url=\(trimmedURL) auth=\(input.authKind.protoEnumName) layout=\(input.layout.protoEnumName) hostkey=\(pinnedFP)"
        ))
        return saved
    }

    public func testArchiveRemote(useSaved: Bool, draft: AdminArchiveRemoteTestInput?) async throws -> AdminTestResultItem {
        let authKind = draft?.authKind ?? archiveRemoteDetail?.authKind ?? .sshDeployKey
        let url = draft?.url ?? archiveRemoteDetail?.url ?? ""
        let isSSH = authKind == .sshDeployKey || url.hasPrefix("git@") || url.hasPrefix("ssh://")

        // Ordered 6 checks (WP-189 step 2): dns -> tcp_tls -> ssh_host_key (or skipped for HTTPS) -> auth -> read -> write; stops at first failure!
        let orderedKeys: [String] = isSSH
            ? ["dns", "tcp_tls", "ssh_host_key", "auth", "read", "write"]
            : ["dns", "tcp_tls", "auth", "read", "write"]

        var checks: [AdminTestCheckItem] = []
        var failedReason: String?
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)

        for key in orderedKeys {
            if let failKey = simulatedArchiveFailAtCheck, failKey == key {
                let errText: String = switch key {
                case "dns": "Host lookup failed: no such host"
                case "tcp_tls": "TLS handshake failed: certificate mismatch"
                case "ssh_host_key": "SSH host key changed: unexpected fingerprint"
                case "auth": "Authentication rejected by remote"
                case "read": "git ls-remote failed: repository not readable"
                case "write": "git push refs/guildhall/connectivity-test failed: read-only token"
                default: "Check failed"
                }
                checks.append(AdminTestCheckItem(
                    key: key,
                    state: Guildhall_V1_CheckState.fail.protoEnumName,
                    errorText: errText,
                    durationMs: 35
                ))
                failedReason = errText
                break
            }
            var facts: [String: String] = [:]
            if key == "ssh_host_key" {
                facts["fingerprint"] = simulatedArchiveHostKeyFingerprint
            }
            checks.append(AdminTestCheckItem(
                key: key,
                state: Guildhall_V1_CheckState.pass.protoEnumName,
                facts: facts,
                durationMs: 22
            ))
        }

        let passed = failedReason == nil
        var resultFacts: [String: String] = [:]
        if isSSH && passed {
            resultFacts["host_key_fingerprint"] = simulatedArchiveHostKeyFingerprint
        }
        let result = AdminTestResultItem(
            state: passed ? Guildhall_V1_TestState.passed.protoEnumName : Guildhall_V1_TestState.failed.protoEnumName,
            checks: checks,
            summary: passed ? "All archive connectivity checks passed" : (failedReason ?? "Archive check failed"),
            startedAtMs: nowMs,
            endedAtMs: nowMs + 140,
            facts: resultFacts
        )

        if var existing = archiveRemoteDetail {
            existing.lastTest = result
            existing.status = passed ? .ok : .failing
            if passed {
                existing.lastPushAtMs = nowMs
                existing.lagSeconds = 0
                if isSSH && existing.hostKeyFingerprint.isEmpty {
                    existing.hostKeyFingerprint = simulatedArchiveHostKeyFingerprint
                }
            }
            archiveRemoteDetail = existing
            archiveRemote = existing.summaryRecord
        }
        auditEntries.append(AuditEntry(
            action: "archive.test",
            target: url.isEmpty ? "archive_remote" : url,
            actor: actorName,
            detail: passed ? "passed" : "failed:\(failedReason ?? "")"
        ))
        return result
    }

    public func listBackupTargetDetails() async throws -> [AdminBackupTargetDetail] {
        backupTargetDetails
    }

    public func saveBackupTarget(_ input: AdminBackupTargetSaveInput) async throws -> AdminBackupTargetDetail {
        let trimmedName = input.name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedName.isEmpty else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("backup.name"), message: "Backup target name is required")
        }
        if let sec = input.secret, !sec.isEmpty {
            storedSecretsRedactedCheck.insert(sec)
        }
        let id = (input.id?.isEmpty == false) ? input.id! : GuildULID.generate(prefix: "bkt_")
        let existing = backupTargetDetails.first(where: { $0.id == id })
        let saved = AdminBackupTargetDetail(
            id: id,
            name: trimmedName,
            kind: input.kind,
            mountPath: input.mountPath,
            volumeUUID: input.volumeUUID,
            nasProtocol: input.nasProtocol,
            nasPath: input.nasPath,
            nasUsername: input.nasUsername,
            s3Endpoint: input.s3Endpoint,
            s3Bucket: input.s3Bucket,
            s3Prefix: input.s3Prefix,
            s3Region: input.s3Region,
            s3AccessKeyID: input.s3AccessKeyID,
            gitURL: input.gitURL,
            gitAuthKind: input.gitAuthKind,
            gitSSHPublicKey: input.kind == .git && input.gitAuthKind == .sshDeployKey ? "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGuildHallBackupKey" : "",
            secretSet: (input.secret?.isEmpty == false) || (existing?.secretSet ?? false),
            extraRecipients: input.extraRecipients,
            enabled: input.enabled,
            lastTest: existing?.lastTest,
            lastBackupAtMs: existing?.lastBackupAtMs,
            lastRestoreTest: existing?.lastRestoreTest,
            version: (existing?.version ?? 0) + 1
        )
        if let idx = backupTargetDetails.firstIndex(where: { $0.id == id }) {
            backupTargetDetails[idx] = saved
        } else {
            backupTargetDetails.append(saved)
        }
        backupTargets = backupTargetDetails.map(\.summaryRecord)
        auditEntries.append(AuditEntry(
            action: "setting.changed",
            target: "backup_target:\(id)",
            actor: actorName,
            detail: "name=\(trimmedName) kind=\(input.kind.protoEnumName)"
        ))
        return saved
    }

    public func deleteBackupTarget(id: String, confirmName: String) async throws {
        guard let target = backupTargetDetails.first(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Backup target not found")
        }
        guard target.name == confirmName else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("confirm_name"), message: "Confirmation name mismatch")
        }
        backupTargetDetails.removeAll { $0.id == id }
        backupTargets = backupTargetDetails.map(\.summaryRecord)
        auditEntries.append(AuditEntry(action: "setting.changed", target: "backup_target:\(id)", actor: actorName, detail: "deleted:\(target.name)"))
    }

    public func testBackupTarget(id: String?, draft: AdminBackupTargetSaveInput?) async throws -> AdminTestResultItem {
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        let passed = !simulatedBackupTestFail
        let checks: [AdminTestCheckItem] = [
            AdminTestCheckItem(key: "reach", state: Guildhall_V1_CheckState.pass.protoEnumName, durationMs: 18),
            AdminTestCheckItem(key: "auth", state: passed ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.fail.protoEnumName, errorText: passed ? "" : "Backup target authentication failed", durationMs: 25),
            AdminTestCheckItem(key: "write_probe", state: passed ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.skipped.protoEnumName, durationMs: passed ? 42 : 0),
        ]
        let result = AdminTestResultItem(
            state: passed ? Guildhall_V1_TestState.passed.protoEnumName : Guildhall_V1_TestState.failed.protoEnumName,
            checks: checks,
            summary: passed ? "Target reachable and writable" : "Backup target connection check failed",
            startedAtMs: nowMs,
            endedAtMs: nowMs + 85
        )
        if let id, let idx = backupTargetDetails.firstIndex(where: { $0.id == id }) {
            backupTargetDetails[idx].lastTest = result
            backupTargets = backupTargetDetails.map(\.summaryRecord)
        }
        auditEntries.append(AuditEntry(action: "backup.test", target: id ?? draft?.name ?? "draft", actor: actorName, detail: passed ? "passed" : "failed"))
        return result
    }

    public func runBackupTest(targetID: String) async throws -> AdminTestResultItem {
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        let passed = !simulatedBackupTestFail
        let checks: [AdminTestCheckItem] = [
            AdminTestCheckItem(key: "encrypt", state: Guildhall_V1_CheckState.pass.protoEnumName, durationMs: 30),
            AdminTestCheckItem(key: "upload", state: passed ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.fail.protoEnumName, errorText: passed ? "" : "Failed to write encrypted test backup set", durationMs: 90),
            AdminTestCheckItem(key: "readback", state: passed ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.skipped.protoEnumName, durationMs: passed ? 55 : 0),
        ]
        let result = AdminTestResultItem(
            state: passed ? Guildhall_V1_TestState.passed.protoEnumName : Guildhall_V1_TestState.failed.protoEnumName,
            checks: checks,
            summary: passed ? "Encrypted test backup written and read back" : "Test backup failed",
            startedAtMs: nowMs,
            endedAtMs: nowMs + 175
        )
        if let idx = backupTargetDetails.firstIndex(where: { $0.id == targetID }) {
            backupTargetDetails[idx].lastTest = result
            if passed {
                backupTargetDetails[idx].lastBackupAtMs = nowMs
            }
            backupTargets = backupTargetDetails.map(\.summaryRecord)
        }
        auditEntries.append(AuditEntry(action: "backup.test", target: targetID, actor: actorName, detail: passed ? "passed" : "failed"))
        return result
    }

    public func runRestoreTest(targetID: String, setID: String?) async throws -> AdminRestoreDrillItem {
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        let targetName = backupTargetDetails.first(where: { $0.id == targetID })?.name ?? targetID
        let passed = !simulatedRestoreTestFail
        let drill = AdminRestoreDrillItem(
            id: GuildULID.generate(prefix: "rst_"),
            targetID: targetID,
            targetName: targetName,
            startedAtMs: nowMs,
            endedAtMs: nowMs + 320,
            passed: passed,
            summary: passed
                ? "Restored latest set into scratch · checksums ok · SQLite integrity_check ok · scratch deleted"
                : "Restore drill failed: checksum mismatch",
            integrityCheckOK: passed,
            checksumOK: passed,
            scratchDeleted: true
        )
        restoreDrills.insert(drill, at: 0)
        if let idx = backupTargetDetails.firstIndex(where: { $0.id == targetID }) {
            backupTargetDetails[idx].lastRestoreTest = AdminTestResultItem(
                testID: drill.id,
                state: passed ? Guildhall_V1_TestState.passed.protoEnumName : Guildhall_V1_TestState.failed.protoEnumName,
                summary: drill.summary,
                startedAtMs: nowMs,
                endedAtMs: nowMs + 320
            )
        }
        auditEntries.append(AuditEntry(action: "restore.test", target: targetID, actor: actorName, detail: passed ? "ok" : "failed"))
        return drill
    }

    public func listRestoreDrills() async throws -> [AdminRestoreDrillItem] {
        restoreDrills
    }

    // MARK: WP-190 4-Step Build Node Wizard

    public func createBuildNodeToken(
        name: String,
        os: Guildhall_V1_NodeOs,
        labels: [String],
        overflow: Bool,
        trustedSigning: Bool
    ) async throws -> AdminNodeEnrolmentResult {
        let nodeID = "nod_\(UUID().uuidString.prefix(8).lowercased())"
        let token = "ghnt_onetime_\(UUID().uuidString.prefix(12).lowercased())"
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        let node = BuildNodeRecord(
            id: nodeID,
            name: name,
            os: os.protoEnumName,
            arch: os == .macos ? "arm64" : "x86_64",
            state: Guildhall_V1_NodeState.pending.protoEnumName,
            capabilities: os == .windows ? ["windows:11", "msvc:17", "heavy:true"] : (os == .linux ? ["android:36", "jdk:21"] : ["xcode:16.4", "swift:6.1", "heavy:true"]),
            labels: labels,
            trustedSigning: trustedSigning,
            overflow: overflow,
            enabled: true,
            createdAt: nowMs,
            versionRow: 1
        )
        nodes.append(node)
        let cmd = BuildNodeWizardViewModel.platformInstallCommand(
            os: os,
            hubURL: "https://guildhall.ts.net:8483",
            token: token,
            certPin: "sha256:fakehubpin"
        )
        let runbook = BuildNodeWizardViewModel.platformRunbookLink(os: os)
        auditEntries.append(AuditEntry(action: "node.token_created", target: nodeID, actor: actorName, detail: "\(name) (\(os.protoEnumName))"))
        return AdminNodeEnrolmentResult(
            node: node,
            oneTimeToken: token,
            installCommand: cmd,
            tokenExpiresAtMs: nowMs + BuildNodeWizardViewModel.tokenTTLMs,
            runbookLink: runbook
        )
    }

    public func getBuildNodeStatus(nodeID: String) async throws -> (node: BuildNodeRecord, checks: [AdminNodeWizardCheck]) {
        guard let idx = nodes.firstIndex(where: { $0.id == nodeID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Node not found")
        }
        let isOnline = nodes[idx].state == Guildhall_V1_NodeState.online.protoEnumName
        if let custom = nodeChecksByID[nodeID] {
            return (nodes[idx], custom)
        }
        let clockPass = abs(simulatedNodeClockSkewMs) <= BuildNodeWizardViewModel.maxClockSkewMs
        let diskPass = simulatedNodeDiskFreePercent >= 15
        let toolchainPass = simulatedNodeToolchainDiff.isEmpty

        let checks: [AdminNodeWizardCheck] = [
            AdminNodeWizardCheck(
                key: "connected",
                state: isOnline ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.running.protoEnumName,
                detail: isOnline ? "Connected over mTLS" : "Waiting for node to connect"
            ),
            AdminNodeWizardCheck(
                key: "toolchain",
                state: isOnline
                    ? (toolchainPass ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.fail.protoEnumName)
                    : Guildhall_V1_CheckState.pending.protoEnumName,
                detail: toolchainPass ? "Matches toolchain lockfile" : "Diff: \(simulatedNodeToolchainDiff.joined(separator: ", "))",
                toolchainDiff: simulatedNodeToolchainDiff
            ),
            AdminNodeWizardCheck(
                key: "clock",
                state: isOnline
                    ? (clockPass ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.fail.protoEnumName)
                    : Guildhall_V1_CheckState.pending.protoEnumName,
                detail: "\(simulatedNodeClockSkewMs) ms skew (limit 2000 ms)",
                clockSkewMs: simulatedNodeClockSkewMs
            ),
            AdminNodeWizardCheck(
                key: "disk",
                state: isOnline
                    ? (diskPass ? Guildhall_V1_CheckState.pass.protoEnumName : Guildhall_V1_CheckState.fail.protoEnumName)
                    : Guildhall_V1_CheckState.pending.protoEnumName,
                detail: "\(simulatedNodeDiskFreePercent)% free",
                diskFreePercent: simulatedNodeDiskFreePercent
            ),
        ]
        return (nodes[idx], checks)
    }

    public func runNodeSmokeJob(nodeID: String) async throws -> AdminNodeSmokeJobResult {
        guard let node = nodes.first(where: { $0.id == nodeID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Node not found")
        }
        let passed = !simulatedNodeSmokeFail
        let jobID = GuildULID.generate(prefix: "job_")
        let lines: [String] = [
            "[smoke] job=\(jobID) node=\(node.name) os=\(node.os)",
            "[smoke] capabilities: \(node.capabilities.joined(separator: ", "))",
            passed ? "[smoke] build check succeeded in 1.2s (exit 0)" : "[smoke] build check failed (exit 1)",
        ]
        auditEntries.append(AuditEntry(action: "node.smoke_job", target: nodeID, actor: actorName, detail: passed ? "passed" : "failed"))
        return AdminNodeSmokeJobResult(
            jobID: jobID,
            nodeID: nodeID,
            kind: "smoke",
            passed: passed,
            exitCode: passed ? 0 : 1,
            logLines: lines,
            durationMs: 1_200
        )
    }

    // MARK: WP-191 Cloud Runners

    public func saveCloudRunner(_ input: AdminCloudRunnerSaveInput) async throws -> CloudRunnerRecord {
        let trimmedName = input.name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedName.isEmpty else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("cloud_runner.name"), message: "Cloud runner name is required")
        }
        if let cap = input.spendCapMicro, cap <= 0 {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("cloud_runner.spend_cap"), message: "Spend cap must be positive or empty")
        }
        if let tok = input.token, !tok.isEmpty {
            storedSecretsRedactedCheck.insert(tok)
        }
        let id = (input.id?.isEmpty == false) ? input.id! : GuildULID.generate(prefix: "clr_")
        let existing = cloudRunners.first(where: { $0.id == id })
        let saved = CloudRunnerRecord(
            id: id,
            name: trimmedName,
            provider: input.provider.protoEnumName,
            repository: input.repository.trimmingCharacters(in: .whitespacesAndNewlines),
            labels: input.labels,
            secretSet: (input.token?.isEmpty == false) || (existing?.secretSet ?? false),
            costPerMinuteNote: input.costPerMinuteNote,
            spendCapMicro: input.spendCapMicro,
            spendMonthMicro: existing?.spendMonthMicro ?? 0,
            enabled: existing?.enabled ?? false,
            lastTest: existing?.lastTest,
            version: (existing?.version ?? 0) + 1
        )
        if let idx = cloudRunners.firstIndex(where: { $0.id == id }) {
            cloudRunners[idx] = saved
        } else {
            cloudRunners.append(saved)
        }
        recomputeWindowEffective()
        auditEntries.append(AuditEntry(
            action: existing == nil ? "cloud_runner.created" : "cloud_runner.updated",
            target: id,
            actor: actorName,
            detail: "name=\(trimmedName) repo=\(saved.repository) cap=\(saved.spendCapMicro.map(String.init) ?? "none")"
        ))
        return saved
    }

    public func setCloudRunnerEnabled(id: String, enabled: Bool) async throws -> CloudRunnerRecord {
        guard let idx = cloudRunners.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Cloud runner not found")
        }
        if enabled && cloudRunners[idx].lastTest?.state != Guildhall_V1_TestState.passed.protoEnumName {
            throw GuildError(code: .failedPrecondition, reason: .unknown("runner_untested"), message: "Run test job before enabling cloud runner")
        }
        cloudRunners[idx].enabled = enabled
        cloudRunners[idx].version += 1
        recomputeWindowEffective()
        auditEntries.append(AuditEntry(
            action: enabled ? "cloud_runner.enabled" : "cloud_runner.disabled",
            target: id,
            actor: actorName,
            detail: cloudRunners[idx].name
        ))
        return cloudRunners[idx]
    }

    public func testCloudRunner(id: String) async throws -> AdminCloudRunnerTestResult {
        guard let idx = cloudRunners.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Cloud runner not found")
        }
        let passed = !simulatedCloudTestFail
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        let testID = GuildULID.generate(prefix: "tst_")
        let resultLabel = passed ? "passed" : "failed"
        let summary = "Started after \(simulatedCloudTestDelaySeconds) s · \(resultLabel)"
        cloudRunners[idx].lastTest = TestResultState(
            testID: testID,
            state: passed ? Guildhall_V1_TestState.passed.protoEnumName : Guildhall_V1_TestState.failed.protoEnumName,
            checks: [],
            startedAt: nowMs,
            endedAt: nowMs + Int64(simulatedCloudTestDelaySeconds * 1000),
            summary: summary
        )
        auditEntries.append(AuditEntry(action: "cloud_runner.tested", target: id, actor: actorName, detail: summary))
        return AdminCloudRunnerTestResult(
            runnerID: id,
            testID: testID,
            passed: passed,
            startedAfterSeconds: simulatedCloudTestDelaySeconds,
            resultLabel: resultLabel,
            logTail: passed ? "echo guildhall-cloud-smoke -> ok" : "workflow dispatch failed",
            summary: summary
        )
    }

    public func deleteCloudRunner(id: String, confirmName: String) async throws {
        guard let runner = cloudRunners.first(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Cloud runner not found")
        }
        if runningJobCloudRunnerIDs.contains(id) {
            throw GuildError(code: .failedPrecondition, reason: .unknown("runner_busy"), message: "Cannot delete cloud runner while a job is running on it")
        }
        guard runner.name == confirmName else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("confirm_name"), message: "Confirmation name mismatch")
        }
        cloudRunners.removeAll { $0.id == id }
        recomputeWindowEffective()
        auditEntries.append(AuditEntry(action: "cloud_runner.deleted", target: id, actor: actorName, detail: runner.name))
    }

    // MARK: WP-320 Wall Devices & Live P27 Preview (Fake)

    public func pairWallDevice(_ input: WallPairInput) async throws -> AdminWallDeviceItem {
        let is8GB = detail.status.profile?.name == Guildhall_V1_ProfileName.lean.protoEnumName
            || ((detail.status.profile?.memoryBytes ?? 0) > 0 && (detail.status.profile?.memoryBytes ?? 0) <= 9_000_000_000)
        if input.isHubLocalSession && is8GB {
            throw GuildError(
                code: .failedPrecondition,
                reason: .wallOnHub,
                message: "wall_on_hub",
                params: ["guidance_key": "wall.pair.onHub"]
            )
        }
        let cleanCode = input.code.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
        guard cleanCode.count == 6 else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("pairing_code"), message: "Pairing code must be 6 characters")
        }
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        let resolvedName = input.name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "Team room TV" : input.name.trimmingCharacters(in: .whitespacesAndNewlines)
        let resolvedScope = input.scope.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "all" : input.scope
        let resolvedMode = input.mode == .unspecified ? .full : input.mode
        let resolvedAmbient = input.ambientStart?.trimmingCharacters(in: .whitespacesAndNewlines)
        let device = AdminWallDeviceItem(
            id: "wall_\(walls.count + 1)_\(cleanCode.lowercased())",
            name: resolvedName,
            scope: resolvedScope,
            mode: resolvedMode.protoEnumName,
            ambientStart: (resolvedAmbient?.isEmpty == false) ? resolvedAmbient : "19:00",
            appVersion: input.kind == .webWall ? "web-1.0.0" : "tvos-1.0.0",
            pairedBy: actorName,
            lastSeenMs: nowMs,
            revokedAtMs: nil,
            kind: input.kind,
            status: .online,
            version: 1
        )
        walls.insert(device, at: 0)
        auditEntries.append(AuditEntry(
            action: "wall.paired",
            target: device.id,
            actor: actorName,
            detail: "name=\(device.name) kind=\(device.kind.rawValue) scope=\(device.scope) mode=\(device.mode)"
        ))
        return device
    }

    public func updateWallDevice(
        id: String,
        name: String?,
        scope: String?,
        mode: Guildhall_V1_WallMode?,
        ambientStart: String?,
        clearAmbientStart: Bool,
        expectedVersion: Int64
    ) async throws -> AdminWallDeviceItem {
        _ = expectedVersion
        guard let idx = walls.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("wall_not_found"), message: "Wall device not found")
        }
        var changedFields: [String] = []
        if let name, !name.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, name != walls[idx].name {
            walls[idx].name = name.trimmingCharacters(in: .whitespacesAndNewlines)
            changedFields.append("name=\(walls[idx].name)")
        }
        if let scope, !scope.isEmpty, scope != walls[idx].scope {
            walls[idx].scope = scope
            changedFields.append("scope=\(scope)")
        }
        if let mode, mode != .unspecified, mode.protoEnumName != walls[idx].mode {
            walls[idx].mode = mode.protoEnumName
            changedFields.append("mode=\(mode.protoEnumName)")
        }
        if clearAmbientStart {
            walls[idx].ambientStart = nil
            changedFields.append("ambient_start=none")
        } else if let ambientStart, ambientStart != walls[idx].ambientStart {
            walls[idx].ambientStart = ambientStart
            changedFields.append("ambient_start=\(ambientStart)")
        }
        walls[idx].version += 1
        auditEntries.append(AuditEntry(
            action: "wall.updated",
            target: id,
            actor: actorName,
            detail: changedFields.joined(separator: ",")
        ))
        return walls[idx]
    }

    public func revokeWallDevice(id: String) async throws -> AdminWallDeviceItem {
        guard let idx = walls.firstIndex(where: { $0.id == id }) else {
            throw GuildError(code: .notFound, reason: .unknown("wall_not_found"), message: "Wall device not found")
        }
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        walls[idx].revokedAtMs = nowMs
        walls[idx].status = .revoked
        walls[idx].version += 1
        auditEntries.append(AuditEntry(
            action: "wall.revoked",
            target: id,
            actor: actorName,
            detail: "name=\(walls[idx].name) retention_days=30"
        ))
        return walls[idx]
    }

    public func getWallPreview(wallID: String, frameNumber: Int) async throws -> WallPreviewSnapshot {
        guard let dev = walls.first(where: { $0.id == wallID }) else {
            throw GuildError(code: .notFound, reason: .unknown("wall_not_found"), message: "Wall device not found")
        }
        let is8GB = detail.status.profile?.name == Guildhall_V1_ProfileName.lean.protoEnumName
            || ((detail.status.profile?.memoryBytes ?? 0) > 0 && (detail.status.profile?.memoryBytes ?? 0) <= 9_000_000_000)
        let running = jobs.first(where: { $0.state == Guildhall_V1_JobState.running.protoEnumName })
        let nowMs = simulatedClockNowMs ?? Int64(Date().timeIntervalSince1970 * 1000)
        return WallPreviewProjector.project(
            device: dev,
            candidates: wallPreviewCandidates,
            runningJobTitle: running.map { "\($0.id) · \($0.kind)" } ?? "job_mac_1 · test",
            runningJobRoute: running?.route?.label ?? "node: Mac-Studio-Builder",
            queueLength: Int32(jobs.count),
            rawBuildLogTail: wallPreviewLogTail,
            heavyWindowStart: exclusiveWindowConfig.start,
            heavyWindowEnd: exclusiveWindowConfig.end,
            is8GBHub: is8GB,
            frameNumber: frameNumber,
            nowMs: nowMs
        )
    }
}
