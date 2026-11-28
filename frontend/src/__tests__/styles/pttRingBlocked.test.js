// =============================================================================
// pttRingBlocked.test.js — the refused PTT ring reads as crit, halos included
// =============================================================================
// .ptt-ring draws two cyan halo rings (::before / ::after). When PTT is
// refused the ring turns --crit; the halos must follow, built from the token
// (no colour literals), and the glow stays off.

import { describe, it, expect } from 'vitest';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const css = readFileSync(join(dirname(fileURLToPath(import.meta.url)), '../../styles/lattice.css'), 'utf8');

// Body of the first rule whose selector list is exactly `selector`.
function ruleBody(selector) {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const hit = css.match(new RegExp(`(^|\\n)${escaped}\\s*\\{([^}]*)\\}`));
  return hit ? hit[2] : null;
}

describe('PttRingBlocked', () => {
  it.each(['.ptt-ring.blocked::before', '.ptt-ring.blocked::after'])(
    '%s takes its border colour from --crit with no literal',
    (selector) => {
      const body = ruleBody(selector);
      expect(body).not.toBeNull();
      const border = body.match(/border-color\s*:\s*([^;]+);/);
      expect(border).not.toBeNull();
      expect(border[1]).toContain('var(--crit)');
      expect(border[1]).not.toMatch(/#[0-9a-f]{3,8}\b|rgba?\(|hsla?\(/i);
    },
  );

  it('keeps the glow off on the blocked ring', () => {
    expect(ruleBody('.ptt-ring.blocked')).toMatch(/box-shadow\s*:\s*none\s*;/);
  });
});
