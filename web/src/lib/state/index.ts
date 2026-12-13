// Lightweight state exports for the app shell.
// Note: full topic reducers and `createTopicStore` live in `./reducers` and `./topicStore`
// so the shell doesn't eagerly bundle `stream_pb.ts` and all 21 stream payload protos.

export {
  CLEAR_DEBOUNCE_MS,
  UNREACHABLE_THRESHOLD_MS,
  WINDOW_BEFORE_BANNER_MS,
  createHubStatusStore,
  hubStatusStore,
  type HubStatusStore,
  type HubStatusStoreOptions,
  type HubStatusStoreSnapshot,
  type StreamStatusInput,
  type WindowBannerInfo
} from './hubStatusStore';

export {
  DEGRADED_KIND_NAMES,
  degradedPriority,
  deriveHeaderIndicator,
  hubStatusFromProto,
  sortDegradedKinds,
  type AlertCountsState,
  type DegradedReasonState,
  type DiskStatusState,
  type HeaderIndicatorState,
  type HubProfileState,
  type HubQueueStatusState,
  type HubStatusState,
  type KillSwitchStatusState,
  type MemoryStatusState,
  type OnDutyNowState,
  type OnDutyPersonState,
  type UpsStatusState,
  type WindowStatusState
} from './hubStatusModel';

export {
  authStore,
  createAuthStore,
  type AuthLifecycleStatus,
  type AuthStore,
  type AuthStoreOptions,
  type AuthStoreState
} from './authStore';

export {
  streamRefStore,
  type StreamHandle,
  type StreamRefStore
} from './streamRef';
