import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { equals, fromBinary, fromJsonString, toBinary } from '@bufbuild/protobuf';
import { describe, expect, it } from 'vitest';
import { UpdateSettingsRequestSchema } from './index.js';

// contract/testdata/hub/v1, which the Go golden test reads too (CTR-03).
const golden = join(import.meta.dirname, '..', '..', '..', '..', 'contract', 'testdata', 'hub', 'v1');

describe('golden UpdateSettingsRequest', () => {
  it('decodes the same request from the binary and the JSON file', () => {
    const bin = new Uint8Array(readFileSync(join(golden, 'update_settings_request.binpb')));
    const fromBin = fromBinary(UpdateSettingsRequestSchema, bin);
    const fromJson = fromJsonString(UpdateSettingsRequestSchema, readFileSync(join(golden, 'update_settings_request.json'), 'utf8'));
    expect(equals(UpdateSettingsRequestSchema, fromBin, fromJson)).toBe(true);
    expect(fromBin.settings?.displayName).toBe('Acasă');
    expect(fromBin.expectedConfigRevision).toBe(3n);
    expect(toBinary(UpdateSettingsRequestSchema, fromJson)).toEqual(bin);
  });
});
