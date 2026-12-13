import { readdirSync, readFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { JsonValue } from '@bufbuild/protobuf';
import { describe, expect, it } from 'vitest';
import {
  ALL_TOPIC_KINDS,
  decodeServerFrameJson,
  newInitialState,
  reduceTopic,
  type TopicKind
} from './reducers';

interface ConformanceStep {
  step: number;
  comment?: string;
  frame: JsonValue;
  expect_state: Record<string, unknown>;
}

interface ConformanceFixture {
  schema_version: number;
  protocol_version: number;
  name: string;
  description: string;
  topic: string;
  topic_kind: TopicKind;
  frames: ConformanceStep[];
}

const here = dirname(fileURLToPath(import.meta.url));
const conformanceDir = resolve(here, '../../../../contracts/conformance');

const fixtureFiles = readdirSync(conformanceDir)
  .filter((name) => name.endsWith('.json') && name !== 'schema.json')
  .sort();

describe('contracts/conformance cross-platform reducer suite (WP-160)', () => {
  it('loads all 14 seed conformance fixtures covering all 9 topics', () => {
    expect(fixtureFiles.length).toBeGreaterThanOrEqual(14);

    const coveredKinds = new Set<TopicKind>();
    for (const file of fixtureFiles) {
      const fixture = JSON.parse(
        readFileSync(join(conformanceDir, file), 'utf8')
      ) as ConformanceFixture;
      coveredKinds.add(fixture.topic_kind);
    }

    for (const kind of ALL_TOPIC_KINDS) {
      expect(coveredKinds.has(kind), `missing fixture for topic_kind "${kind}"`).toBe(true);
    }
  });

  for (const file of fixtureFiles) {
    const fixture = JSON.parse(
      readFileSync(join(conformanceDir, file), 'utf8')
    ) as ConformanceFixture;

    it(`${file} (${fixture.topic_kind}): reduces all ${fixture.frames.length} steps identically`, () => {
      let state = newInitialState(fixture.topic_kind, fixture.topic);

      for (const step of fixture.frames) {
        const beforeSnapshot = JSON.stringify(state);
        const frame = decodeServerFrameJson(step.frame);
        const next = reduceTopic(fixture.topic_kind, state as never, frame);

        // Verify pure reducer immutability: previous state must never be mutated.
        expect(JSON.stringify(state)).toBe(beforeSnapshot);

        // Verify exact deep structural equality against canonical Go reference expect_state.
        expect(next, `${file} step ${step.step} (${step.comment ?? ''})`).toEqual(
          step.expect_state
        );

        state = next;
      }
    });
  }
});
