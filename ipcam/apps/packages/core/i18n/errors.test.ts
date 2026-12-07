import { Code } from '@connectrpc/connect';
import { ErrorReason } from '@ipcam/api';
import { describe, expect, it } from 'vitest';
import { errorText } from './errors.js';

const reasons = Object.values(ErrorReason).filter(
  (v): v is ErrorReason => typeof v === 'number' && v !== ErrorReason.UNSPECIFIED,
);

describe('errorText (CTR-13)', () => {
  it('has a Romanian and an English text for every reason', () => {
    expect(reasons.length).toBe(23);
    for (const r of reasons) {
      for (const lang of ['ro', 'en'] as const) {
        const text = errorText(r, Code.Internal, lang);
        expect(text, `${ErrorReason[r]} ${lang}`).not.toBe('');
        expect(text, `${ErrorReason[r]} ${lang}`).not.toBe(errorText(ErrorReason.UNSPECIFIED, Code.Internal, lang));
      }
    }
  });

  it('falls back to the text of the code for an unknown reason', () => {
    const unknown = 9999 as ErrorReason;
    expect(errorText(unknown, Code.Unavailable, 'ro')).toBe(errorText(ErrorReason.UNSPECIFIED, Code.Unavailable, 'ro'));
    expect(errorText(unknown, Code.Unavailable, 'en')).not.toBe(errorText(unknown, Code.Internal, 'en'));
  });
});
