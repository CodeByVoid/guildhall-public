// Unified entry point for all 9 Guild Hall stream topic reducers (ADR 0055).

import type { ServerFrame } from '$lib/gen/guildhall/v1/stream_pb';
import { newBuildqState, reduceBuildq, type BuildqState } from './buildq';
import { newHubState, reduceHub, type HubState } from './hub';
import { newJobState, reduceJob, type JobState } from './job';
import { newMeState, reduceMe, type MeState } from './me';
import { newProjectState, reduceProject, type ProjectState } from './project';
import { newSigningState, reduceSigning, type SigningState } from './signing';
import { newTeamState, reduceTeam, type TeamState } from './team';
import { newThreadState, reduceThread, type ThreadState } from './thread';
import { topicKindOf, type TopicKind } from './types';
import { newWallState, reduceWall, type WallState } from './wall';

export type AnyTopicState =
  | ThreadState
  | ProjectState
  | MeState
  | BuildqState
  | JobState
  | HubState
  | TeamState
  | WallState
  | SigningState;

export interface TopicStateMap {
  thread: ThreadState;
  project: ProjectState;
  me: MeState;
  buildq: BuildqState;
  job: JobState;
  hub: HubState;
  team: TeamState;
  wall: WallState;
  signing: SigningState;
}

export function newInitialState<K extends TopicKind>(kind: K, topic: string): TopicStateMap[K] {
  switch (kind) {
    case 'thread':
      return newThreadState(topic) as TopicStateMap[K];
    case 'project':
      return newProjectState(topic) as TopicStateMap[K];
    case 'me':
      return newMeState() as TopicStateMap[K];
    case 'buildq':
      return newBuildqState() as TopicStateMap[K];
    case 'job':
      return newJobState(topic) as TopicStateMap[K];
    case 'hub':
      return newHubState() as TopicStateMap[K];
    case 'team':
      return newTeamState() as TopicStateMap[K];
    case 'wall':
      return newWallState() as TopicStateMap[K];
    case 'signing':
      return newSigningState() as TopicStateMap[K];
  }
}

export function reduceTopic<K extends TopicKind>(
  kind: K,
  prev: TopicStateMap[K],
  frame: ServerFrame | null | undefined
): TopicStateMap[K] {
  switch (kind) {
    case 'thread':
      return reduceThread(prev as ThreadState, frame) as TopicStateMap[K];
    case 'project':
      return reduceProject(prev as ProjectState, frame) as TopicStateMap[K];
    case 'me':
      return reduceMe(prev as MeState, frame) as TopicStateMap[K];
    case 'buildq':
      return reduceBuildq(prev as BuildqState, frame) as TopicStateMap[K];
    case 'job':
      return reduceJob(prev as JobState, frame) as TopicStateMap[K];
    case 'hub':
      return reduceHub(prev as HubState, frame) as TopicStateMap[K];
    case 'team':
      return reduceTeam(prev as TeamState, frame) as TopicStateMap[K];
    case 'wall':
      return reduceWall(prev as WallState, frame) as TopicStateMap[K];
    case 'signing':
      return reduceSigning(prev as SigningState, frame) as TopicStateMap[K];
  }
}

export function reduceByTopic(
  prev: AnyTopicState,
  frame: ServerFrame | null | undefined
): AnyTopicState {
  const kind = topicKindOf(prev.topic);
  if (!kind) {
    throw new Error(`Unsupported topic "${prev.topic}"`);
  }
  return reduceTopic(kind, prev as never, frame);
}

export * from './types';
export * from './protocol';
export { newThreadState, reduceThread, type ThreadState } from './thread';
export { newProjectState, reduceProject, type ProjectState } from './project';
export { newMeState, reduceMe, type MeState } from './me';
export { newBuildqState, reduceBuildq, type BuildqState } from './buildq';
export { newJobState, reduceJob, type JobState } from './job';
export {
  deriveHeaderIndicator,
  degradedPriority,
  hubStatusFromProto,
  newHubState,
  reduceHub,
  sortDegradedKinds,
  type HubState
} from './hub';
export { newTeamState, reduceTeam, type TeamState } from './team';
export { newWallState, reduceWall, type WallState } from './wall';
export { newSigningState, reduceSigning, type SigningState } from './signing';
