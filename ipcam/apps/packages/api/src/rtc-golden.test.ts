import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { equals, fromBinary, fromJson, toBinary, type JsonValue } from '@bufbuild/protobuf';
import { BinaryReader } from '@bufbuild/protobuf/wire';
import { describe, expect, it } from 'vitest';
import { FrameSchema } from './index.js';

// contract/testdata/rtc/v1, which the Go golden test writes and the hub's
// bridge test reads (CTR-09): size-delimited frames and their JSON.
const golden = join(import.meta.dirname, '..', '..', '..', '..', 'contract', 'testdata', 'rtc', 'v1');
const names = readdirSync(golden)
  .filter((f) => f.endsWith('.json'))
  .map((f) => f.slice(0, -'.json'.length));

describe('golden rtc.v1 frames', () => {
  it('has the six call shapes', () => {
    expect(names.sort()).toEqual(['bidi', 'client_stream', 'error', 'fragmented', 'server_stream', 'unary']);
  });
  it.each(names)('%s: the binary and JSON files hold the same frames', (name) => {
    const bin = new Uint8Array(readFileSync(join(golden, `${name}.binpb`)));
    const js = JSON.parse(readFileSync(join(golden, `${name}.json`), 'utf8')) as {
      frames: { from: string; frame: JsonValue }[];
    };
    const reader = new BinaryReader(bin);
    for (const { from, frame } of js.frames) {
      expect(['client', 'hub']).toContain(from);
      const fromBin = fromBinary(FrameSchema, reader.bytes());
      const fromJs = fromJson(FrameSchema, frame);
      expect(equals(FrameSchema, fromBin, fromJs)).toBe(true);
      // Go and TS may order a oneof's field differently on the wire, so
      // each side checks its own re-encoding by decoding it back.
      expect(equals(FrameSchema, fromBinary(FrameSchema, toBinary(FrameSchema, fromJs)), fromBin)).toBe(true);
    }
    expect(reader.pos).toBe(bin.length);
  });
});
