package com.guildhall.android.feature.newthread

import com.guildhall.core.data.reducers.ProtoMappers
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.GuildULID
import com.guildhall.core.model.GuildUUIDv7
import com.guildhall.core.model.MessageRecord
import com.guildhall.core.model.ProjectRecord
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.core.model.ThreadRecord
import com.guildhall.core.net.GuildRpcClient
import com.guildhall.v1.CreateThreadRequest
import com.guildhall.v1.MessageKind
import com.guildhall.v1.MessageMode
import com.guildhall.v1.MessageState
import com.guildhall.v1.SaveBudgetRequest
import com.guildhall.v1.SendMessageRequest
import com.guildhall.v1.ThreadStatus
import com.guildhall.v1.ThreadVisibility
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlin.math.roundToLong

enum class NewThreadVisibilityChoice {
    SHARED,
    PRIVATE,
}

enum class NewThreadBackendOption(val wireValue: String) {
    PROJECT_DEFAULT(""),
    HERMES("hermes"),
    CLAUDE_CODE("claude_code"),
    CODEX("codex"),
    ACP("acp:antigravity"),
}

sealed interface ThreadBudgetParseState {
    data object Unlimited : ThreadBudgetParseState
    data class CapMicro(val microUsd: Long) : ThreadBudgetParseState
    data object Invalid : ThreadBudgetParseState
}

enum class NewThreadValidationError {
    PROJECT_REQUIRED_FOR_SHARED,
    TITLE_OR_PROMPT_REQUIRED,
    INVALID_BUDGET,
}

data class CreatedThreadResult(
    val thread: ThreadRecord,
    val firstMessage: MessageRecord? = null,
)

interface NewThreadGateway {
    suspend fun createThread(req: CreateThreadRequest): CreatedThreadResult
    suspend fun saveThreadBudget(req: SaveBudgetRequest) {}
}

class RpcNewThreadGateway(private val rpc: GuildRpcClient) : NewThreadGateway {
    override suspend fun createThread(req: CreateThreadRequest): CreatedThreadResult {
        val resp = rpc.createThread(req)
        val thread = ProtoMappers.thread(resp.thread)
            ?: error("CreateThread returned empty thread")
        val firstMsg = if (resp.hasFirstMessage()) ProtoMappers.message(resp.firstMessage) else null
        return CreatedThreadResult(thread = thread, firstMessage = firstMsg)
    }

    override suspend fun saveThreadBudget(req: SaveBudgetRequest) {
        rpc.saveBudget(req)
    }
}

data class NewThreadUiState(
    val projects: List<ProjectRecord> = emptyList(),
    val selectedProjectId: String? = null,
    val visibility: NewThreadVisibilityChoice = NewThreadVisibilityChoice.SHARED,
    val backend: NewThreadBackendOption = NewThreadBackendOption.PROJECT_DEFAULT,
    val title: String = "",
    val initialPrompt: String = "",
    /** Blank strictly represents Unlimited (R50: nullable budget, ZERO warnings/banners unless set). */
    val budgetDollarsText: String = "",
    val budgetState: ThreadBudgetParseState = ThreadBudgetParseState.Unlimited,
    val idempotencyKey: String = "",
    val validationError: NewThreadValidationError? = null,
    val submitError: String? = null,
    val isSubmitting: Boolean = false,
    val createdThread: ThreadRecord? = null,
) {
    val isPrivateNoticeVisible: Boolean get() = visibility == NewThreadVisibilityChoice.PRIVATE
    val selectedProject: ProjectRecord? get() = projects.firstOrNull { it.id == selectedProjectId }
}

/**
 * MVVM ViewModel for P06 New thread (Dev Plan §10.4, §22 WP-211; Master Plan 19.3, D2, R50):
 * - Project selector (required for Shared; optional for Private scratch thread)
 * - Shared vs Private toggle with mandatory bilingual private-thread notice (D2)
 * - Unlimited budget default (R50: null unless explicitly configured, zero budget banners/warnings)
 * - Idempotent `CreateThread` (reuses stable UUIDv7 `idempotencyKey` per draft) -> navigates directly to P05!
 */
class NewThreadViewModel(
    projects: List<ProjectRecord> = emptyList(),
    preselectedProjectId: String? = null,
    private val currentMemberId: String = "",
    private val gateway: NewThreadGateway? = null,
    private val clock: GuildClock = SystemGuildClock,
    private val onThreadCreated: (CreatedThreadResult) -> Unit = {},
) {
    private val _uiState = MutableStateFlow(
        NewThreadUiState(
            projects = projects,
            selectedProjectId = preselectedProjectId?.takeIf { it.isNotBlank() } ?: projects.firstOrNull()?.id,
            idempotencyKey = GuildUUIDv7.generate(clock.nowMs()),
        ),
    )
    val uiState: StateFlow<NewThreadUiState> = _uiState.asStateFlow()

    fun updateProjects(projects: List<ProjectRecord>, preselectedProjectId: String? = null) {
        _uiState.update { cur ->
            val nextSelected = when {
                !preselectedProjectId.isNullOrBlank() -> preselectedProjectId
                cur.selectedProjectId != null && projects.any { it.id == cur.selectedProjectId } -> cur.selectedProjectId
                cur.visibility == NewThreadVisibilityChoice.SHARED -> projects.firstOrNull()?.id
                else -> null
            }
            cur.copy(projects = projects, selectedProjectId = nextSelected)
        }
    }

    fun selectProject(projectId: String?) {
        _uiState.update {
            it.copy(
                selectedProjectId = projectId?.takeIf { id -> id.isNotBlank() },
                validationError = null,
                submitError = null,
            )
        }
    }

    fun selectVisibility(visibility: NewThreadVisibilityChoice) {
        _uiState.update { cur ->
            val nextProject = if (visibility == NewThreadVisibilityChoice.SHARED && cur.selectedProjectId.isNullOrBlank()) {
                cur.projects.firstOrNull()?.id
            } else {
                cur.selectedProjectId
            }
            cur.copy(
                visibility = visibility,
                selectedProjectId = nextProject,
                validationError = null,
                submitError = null,
            )
        }
    }

    fun selectBackend(option: NewThreadBackendOption) {
        _uiState.update { it.copy(backend = option) }
    }

    fun updateTitle(title: String) {
        _uiState.update { it.copy(title = title, validationError = null, submitError = null) }
    }

    fun updateInitialPrompt(prompt: String) {
        _uiState.update { it.copy(initialPrompt = prompt, validationError = null, submitError = null) }
    }

    fun updateBudgetDollarsText(text: String) {
        val parsed = parseBudget(text)
        _uiState.update {
            it.copy(
                budgetDollarsText = text,
                budgetState = parsed,
                validationError = if (parsed is ThreadBudgetParseState.Invalid) {
                    NewThreadValidationError.INVALID_BUDGET
                } else {
                    null
                },
                submitError = null,
            )
        }
    }

    fun resetForm(preselectedProjectId: String? = null) {
        _uiState.update { cur ->
            NewThreadUiState(
                projects = cur.projects,
                selectedProjectId = preselectedProjectId?.takeIf { it.isNotBlank() } ?: cur.projects.firstOrNull()?.id,
                idempotencyKey = GuildUUIDv7.generate(clock.nowMs()),
            )
        }
    }

    suspend fun createThread(): CreatedThreadResult? {
        val cur = _uiState.value
        val budgetParsed = parseBudget(cur.budgetDollarsText)
        if (budgetParsed is ThreadBudgetParseState.Invalid) {
            _uiState.update { it.copy(validationError = NewThreadValidationError.INVALID_BUDGET) }
            return null
        }

        val projId = cur.selectedProjectId?.takeIf { it.isNotBlank() }
        if (cur.visibility == NewThreadVisibilityChoice.SHARED && projId == null) {
            _uiState.update { it.copy(validationError = NewThreadValidationError.PROJECT_REQUIRED_FOR_SHARED) }
            return null
        }

        val trimmedTitle = cur.title.trim()
        val trimmedPrompt = cur.initialPrompt.trim()
        if (trimmedTitle.isEmpty() && trimmedPrompt.isEmpty()) {
            _uiState.update { it.copy(validationError = NewThreadValidationError.TITLE_OR_PROMPT_REQUIRED) }
            return null
        }

        val nowMs = clock.nowMs()
        val effectiveTitle = trimmedTitle.ifEmpty { trimmedPrompt.take(72) }
        val protoVis = if (cur.visibility == NewThreadVisibilityChoice.PRIVATE) {
            ThreadVisibility.THREAD_VISIBILITY_PRIVATE
        } else {
            ThreadVisibility.THREAD_VISIBILITY_SHARED
        }

        val reqBuilder = CreateThreadRequest.newBuilder()
            .setIdempotencyKey(cur.idempotencyKey)
            .setVisibility(protoVis)
            .setTitle(effectiveTitle)
            .setBackendOverride(cur.backend.wireValue)

        if (projId != null) {
            reqBuilder.setProjectId(projId)
            val firstRepo = cur.projects.firstOrNull { it.id == projId }?.repositoryIds?.firstOrNull()
            if (!firstRepo.isNullOrBlank()) {
                reqBuilder.setRepositoryId(firstRepo)
            }
        }
        if (trimmedPrompt.isNotEmpty()) {
            reqBuilder.setFirstMessage(
                SendMessageRequest.newBuilder()
                    .setClientMsgId(GuildUUIDv7.generate(nowMs))
                    .setText(trimmedPrompt)
                    .setMode(MessageMode.MESSAGE_MODE_QUEUE)
                    .build(),
            )
        }
        val request = reqBuilder.build()

        _uiState.update { it.copy(isSubmitting = true, validationError = null, submitError = null) }

        return try {
            val gw = gateway
            val result = if (gw != null) {
                gw.createThread(request)
            } else {
                val threadId = GuildULID.generate("thr_", nowMs)
                val capMicro = (budgetParsed as? ThreadBudgetParseState.CapMicro)?.microUsd
                val thread = ThreadRecord(
                    id = threadId,
                    projectId = projId.orEmpty(),
                    visibility = protoVis.name,
                    creatorId = currentMemberId,
                    title = effectiveTitle,
                    status = if (trimmedPrompt.isNotEmpty()) {
                        ThreadStatus.THREAD_STATUS_RUNNING.name
                    } else {
                        ThreadStatus.THREAD_STATUS_IDLE.name
                    },
                    backendOverride = cur.backend.wireValue,
                    budgetCapMicro = capMicro,
                    lastSeq = if (trimmedPrompt.isNotEmpty()) 1L else 0L,
                    createdAt = nowMs,
                    updatedAt = nowMs,
                )
                val firstMsg = if (trimmedPrompt.isNotEmpty()) {
                    MessageRecord(
                        id = GuildULID.generate("msg_", nowMs),
                        threadId = threadId,
                        seq = 1L,
                        senderId = currentMemberId,
                        clientMsgId = request.firstMessage.clientMsgId,
                        kind = MessageKind.MESSAGE_KIND_PROMPT.name,
                        mode = MessageMode.MESSAGE_MODE_QUEUE.name,
                        state = MessageState.MESSAGE_STATE_QUEUED.name,
                        text = trimmedPrompt,
                        createdAt = nowMs,
                    )
                } else {
                    null
                }
                CreatedThreadResult(thread = thread, firstMessage = firstMsg)
            }

            // Only call SaveBudget when an explicit positive cap was entered (R50: null == Unlimited).
            if (budgetParsed is ThreadBudgetParseState.CapMicro && gw != null) {
                runCatching {
                    gw.saveThreadBudget(
                        SaveBudgetRequest.newBuilder()
                            .setIdempotencyKey(GuildUUIDv7.generate(nowMs))
                            .setScopeKind("thread")
                            .setScopeId(result.thread.id)
                            .setPeriod("total")
                            .setCapMicro(budgetParsed.microUsd)
                            .build(),
                    )
                }
            }

            _uiState.update {
                it.copy(
                    isSubmitting = false,
                    createdThread = result.thread,
                    submitError = null,
                    idempotencyKey = GuildUUIDv7.generate(clock.nowMs()),
                )
            }
            onThreadCreated(result)
            result
        } catch (t: Throwable) {
            // Keep the same idempotencyKey so a retry submits idempotently!
            _uiState.update {
                it.copy(isSubmitting = false, submitError = t.message ?: "Failed to create thread")
            }
            null
        }
    }

    companion object {
        fun parseBudget(raw: String): ThreadBudgetParseState {
            val trimmed = raw.trim()
            if (trimmed.isEmpty()) return ThreadBudgetParseState.Unlimited
            val normalized = trimmed.removePrefix("$").trim()
            val dollars = normalized.toDoubleOrNull()
            if (dollars == null || !dollars.isFinite() || dollars <= 0.0) {
                return ThreadBudgetParseState.Invalid
            }
            val micro = (dollars * 1_000_000.0).roundToLong()
            if (micro <= 0L) return ThreadBudgetParseState.Invalid
            return ThreadBudgetParseState.CapMicro(micro)
        }
    }
}
