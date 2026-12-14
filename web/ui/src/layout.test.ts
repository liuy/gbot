import { describe, it, expect } from 'vitest'
import fs from 'fs'
import path from 'path'

// html background prevents white flash when Chrome address bar
// collapses/expands on Android. Must be a solid dark color (not gradient)
// because gradient doesn't cover the full viewport during resize.
// Uses a deep blue (#060a14) instead of pure black so body's semi-transparent
// gradient reveals a subtle blue tint through it.
const css = fs.readFileSync(path.resolve(__dirname, 'index.css'), 'utf-8')

describe('Chrome address bar flash prevention', () => {
	it('html element has dark solid background', () => {
		const match = css.match(/html\s*\{[^}]*background:\s*var\(--bg-page,\s*#080d18\)/)
		expect(match).not.toBeNull()
	})
})

describe('desktop three-column shell CSS', () => {
	it('shell flips the root to a row and re-anchors the sidebar and main column', () => {
		expect(css.match(/\.desktop-shell\s*\{[^}]*flex-direction:\s*row/)).not.toBeNull()
		expect(css.match(/\.desktop-shell\s*>\s*\[data-sidebar\]\s*\{[^}]*position:\s*static/)).not.toBeNull()
		expect(css.match(/\.desktop-shell\s*>\s*\[data-sidebar\]\s*\{[^}]*order:\s*-1/)).not.toBeNull()
		expect(css.match(/\.desktop-shell\s*>\s*\[data-main\]\s*\{[^}]*flex:\s*1 1 0%/)).not.toBeNull()
	})
	it('the main column is a stacking context on every platform, not only under the shell', () => {
		// The z-50 task button lives inside the main column while popups are
		// body-level z-40. On phones the sidebar-slide transform used to make
		// the column a context only after the first toggle, so a fresh load
		// let the button poke through the task panel / artifact sheet.
		expect(css.match(/(^|[^.\w-])\[data-main\]\s*\{[^}]*isolation:\s*isolate/)).not.toBeNull()
		expect(css.match(/\.desktop-shell\s*>\s*\[data-main\]\s*\{[^}]*isolation/)).toBeNull()
	})
	it('the scroller reserve matches the composer on every platform, not the phone legacy one', () => {
		// pb-20 (80px) is the phone's reserve (safe-area + attach bubbles);
		// the composer is ~66px (paddings 36 + border 2 + h-7 row 28), so
		// 80px + the wrapper's 16px bottom read as a hole between the stats
		// line and the composer. 76 = 66 + 10 breathing, + safe-area on
		// phones. One rule, both platforms — the user tightened both.
		expect(css.match(/(^|[^.\w-])\.chat-scroll\s*\{[^}]*calc\(76px\s*\+\s*env\(safe-area-inset-bottom,\s*0px\)\)/)).not.toBeNull()
		expect(css.match(/\[data-main\]\s+\.chat-col\s*\{[^}]*padding-bottom:\s*0/)).not.toBeNull()
		expect(css.match(/\.desktop-shell\s+\.chat-scroll/)).toBeNull()
	})

	it('the header hamburger stays visible on desktop (it toggles the nav); the fold keys on nav-collapsed, never on pane state', () => {
		expect(css.match(/\.desktop-shell\s*\[data-hamburger\]\s*\{[^}]*display:\s*none/)).toBeNull()
		expect(css.match(/\.desktop-shell\.nav-collapsed\s*>\s*\[data-sidebar\]/)).not.toBeNull()
		expect(css).not.toMatch(/nav-collapsed[^\n]*pane-open|pane-open[^\n]*nav-collapsed/)
	})

		it('nav-collapsed folds the sidebar to the 52px rail and swaps in the rail icons', () => {
			expect(
				css.match(/\.desktop-shell\.nav-collapsed\s*>\s*\[data-sidebar\]\s*\{[^}]*width:\s*52px/),
			).not.toBeNull()
			expect(
				css.match(/\.desktop-shell\.nav-collapsed\s*\[data-sidebar\]\s*\.sidebar-mini\s*\{\s*display:\s*flex/),
			).not.toBeNull()
			expect(css.match(/\.sidebar-mini\s*\{\s*display:\s*none/)).not.toBeNull()
			expect(
				css.match(/\.desktop-shell\.nav-collapsed\s*>\s*\[data-sidebar\]\s*>\s*\.sidebar-list-height/),
			).not.toBeNull()
			// The pinned sessions header band is a root-level sibling of the list,
			// so the fold must hide it by its own selector or it floats over the
			// rail.
			expect(
				css.match(
					/\.desktop-shell\.nav-collapsed\s*>\s*\[data-sidebar\]\s*>\s*\[data-sessions-header\][^{}]*\{[^}]*display:\s*none/,
				),
			).not.toBeNull()
			expect(
				css.match(
					/\.desktop-shell\.nav-collapsed\s*>\s*\[data-sidebar\]\s*>\s*\[data-settings-btn\]\s*\{[^}]*display:\s*none/,
				),
			).not.toBeNull()
			expect(
				css.match(
					/\[data-sidebar\]\s*\.docked[^{]*\{[^}]*box-shadow:\s*inset 2px 0 0 var\(--color-blue\)/,
				),
			).not.toBeNull()
		})

		it('chat column: the shell lifts the phone cap entirely (user ruling: no max width), and only under .desktop-shell', () => {
			const m = css.match(/\.desktop-shell\s+\.chat-col\s*\{([^}]*)\}/)
			expect(m).not.toBeNull()
			// The wrapper's phone reserve (padding-bottom) is zeroed globally —
			// the scroller's desktop-sized rule owns it now (the [data-main]
			// and .chat-scroll rules).
			expect(m![1].replace(/\s+/g, ' ').trim()).toBe('max-width: none;')
			// One rule, shell-scoped: nothing unscoped may override the
			// max-w-2xl utility the phone path relies on.
			expect(css.match(/\.desktop-shell\s+\.chat-col\s*\{/g)).toEqual(['.desktop-shell .chat-col {'])
			// Sits inside the shell block so it rides the same gate as the rest.
			expect(css.indexOf('.desktop-shell {')).toBeLessThan(css.indexOf('.desktop-shell .chat-col {'))
		})

	it('header column: the shell lifts the header row cap to match the chat column, and only under .desktop-shell', () => {
		const m = css.match(/\.desktop-shell\s+\.header-col\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1].replace(/\s+/g, ' ').trim()).toBe('max-width: none;')
		// One shell-scoped rule, nothing unscoped: an unscoped one would
		// override the max-w-2xl utility the phone path relies on.
		expect(css.match(/\.header-col\s*\{/g)).toEqual(['.header-col {'])
		// The same cap as the chat column, or the header controls drift off
		// the timeline edges; inside the shell block, riding its gate.
		expect(css.indexOf('.desktop-shell {')).toBeLessThan(css.indexOf('.desktop-shell .header-col {'))
	})

	it('composer column: the shell lifts the input bar cap to match the chat column, and only under .desktop-shell', () => {
		const m = css.match(/\.desktop-shell\s+\.composer-col\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1].replace(/\s+/g, ' ').trim()).toBe('max-width: none;')
		// One rule, shell-scoped: an unscoped cap would narrow the phone composer.
		expect(css.match(/\.composer-col\s*\{/g)).toEqual(['.composer-col {'])
		// Inside the shell block, riding its gate. (The chat column carries
		// an extra padding-bottom for its scroller reserve — the composer
		// sits below that reserve, not inside it, so its rule stays bare.)
		expect(css.indexOf('.desktop-shell {')).toBeLessThan(css.indexOf('.desktop-shell .composer-col {'))
	})

	it('pane geometry: width var, grip resize cursor, body fill column', () => {
		expect(css.match(/\.pane\s*\{[^}]*width:\s*var\(--pane-w,\s*480px\)/)).not.toBeNull()
		expect(css.match(/\.pane-grip\s*\{[^}]*cursor:\s*col-resize/)).not.toBeNull()
		expect(css.match(/\.pane-body\s*\{[^}]*position:\s*relative/)).not.toBeNull()
	})

	it('hosted vnc veil: absolute + inset 0 — the shared reparent-root paradigm', () => {
		const m = css.match(/\.pane-body\s*>\s*\.vnc-veil\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1]).toContain('position: absolute')
		expect(m![1]).toContain('inset: 0')
	})

	it('hosted sheet rules: :where(.vnc-sheet) and .pane-hosted take the fill geometry', () => {
		expect(css.match(/\.pane-body\s*:where\(\.vnc-sheet\)\s*\{[^}]*width:\s*100%/)).not.toBeNull()
		expect(css.match(/\.pane-body\s*:where\(\.vnc-sheet\)\s*\{[^}]*height:\s*100%/)).not.toBeNull()
		expect(css.match(/\.pane-hosted\s*\{[^}]*width:\s*100%/)).not.toBeNull()
		expect(css.match(/\.pane-hosted\s*\{[^}]*height:\s*100%/)).not.toBeNull()
	})

	it('hosted artifact sheet: absolute + the height pin (inline height needs !important)', () => {
		const m = css.match(/\.pane-body\s*>\s*\.artifact-sheet\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1]).toContain('position: absolute')
		expect(m![1]).toContain('height: 100% !important')
	})

	it('hosted settings page: one declaration flips the tailwind fixed stack', () => {
		const m = css.match(/\.pane-body\s*>\s*\.pane-hosted-page\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1]).toContain('position: absolute')
	})

	it('source order: hosted rules sit after the base .vnc-sheet rule so .vnc-max still wins', () => {
		const vncSheet = css.indexOf('.vnc-sheet {')
		expect(vncSheet).toBeGreaterThanOrEqual(0)
		expect(vncSheet).toBeLessThan(css.indexOf('.pane-hosted {'))
		expect(vncSheet).toBeLessThan(css.indexOf('.pane-body > .vnc-veil'))
		expect(vncSheet).toBeLessThan(css.indexOf('.pane-body > .artifact-sheet'))
		expect(vncSheet).toBeLessThan(css.indexOf('.pane-body > .pane-hosted-page'))
	})

	it('mobile pin: the base .artifact-sheet block keeps its sheet geometry', () => {
		const m = css.match(/\.artifact-sheet\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1]).toContain('position: fixed')
		expect(m![1]).toContain('top: 0; left: 0; right: 0')
		expect(m![1]).toContain('height: 0')
	})
})

describe('one 44px bar standard', () => {
	it('the list cap subtracts both 44px bands (pinned sessions header + gear footer), not the old 80px', () => {
		const m = css.match(
			/\.sidebar-list-height\s*\{\s*max-height:\s*calc\(100dvh - (\d+)px - (\d+)px - env\(safe-area-inset-top, 0px\)\);\s*\}/,
		)
		expect(m).not.toBeNull()
		expect(m![1]).toBe('44')
		expect(m![2]).toBe('44')
	})

	it('hosted artifact sheet hides the phone handle; keyed on pane-hosted so the phone sheet keeps it', () => {
		const m = css.match(/\.artifact-sheet\.pane-hosted\s+\.sheet-handle\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1]).toContain('display: none')
		expect(css.match(/\n\.sheet-handle\s*\{[^}]*display:\s*none/)).toBeNull()
	})

	it('hosted artifact sheet hides the phone drag handle (the pane owns the geometry)', () => {
		expect(css).toContain('.artifact-sheet.pane-hosted .sheet-handle { display: none; }')
		// The .artifact-bar restyle rules stay dead: the bar never carried that
		// class, and re-pointing them would change hosted visuals.
		expect(css).not.toContain('.artifact-bar')
	})

	it('phone artifact bar: full-bleed band like the plugin/VNC panels', () => {
		// Attribute selector: the bar carries data-artifact-bar only — a class
		// selector here would be dead text (and the legacy .artifact-bar rules
		// upstream must stay dead).
		const bar = css.match(/\.artifact-sheet:not\(\.pane-hosted\) > \[data-artifact-bar\]\s*\{([^}]*)\}/)
		expect(bar).not.toBeNull()
		// Full-bleed band: safe-area above, no side margins — the chevron
		// geometry (px-3.5 + shared -ml-1.5) then matches the plugin bar
		// pixel for pixel, with no card corner to confuse the eye's ruler.
		expect(bar![1].replace(/\s+/g, ' ')).toContain('margin-top: env(safe-area-inset-top, 0px);')
		expect(bar![1].replace(/\s+/g, ' ')).not.toContain('margin-left')
		// The frame goes edge-to-edge under the band (the floating-card
		// margins live on the desktop hosted pane only).
		const frames = css.match(
			/\.artifact-sheet:not\(\.pane-hosted\) > iframe,\s*\.artifact-sheet:not\(\.pane-hosted\) > \.gltf-host\s*\{([^}]*)\}/,
		)
		expect(frames).not.toBeNull()
		expect(frames![1].replace(/\s+/g, ' ').trim()).toBe('margin: 0; border-radius: 0;')
	})

	it('phone artifact bar: the walk hint re-flows static in the meta slot', () => {
		const m = css.match(/\.artifact-sheet:not\(\.pane-hosted\) \.walk-hint\s*\{([^}]*)\}/)
		expect(m).not.toBeNull()
		expect(m![1]).toContain('position: static')
		expect(m![1]).toContain('transform: none')
		expect(m![1]).toContain('animation: none')
	})
})

// ── M10: elevation tokens ───────────────────────────────────────────────────
describe('elevation tokens', () => {
	it('defines the two shadow tiers and the popover radius in :root', () => {
		expect(css.match(/--shadow-popover:\s*0 8px 24px rgba\(0,\s*0,\s*0,\s*0?\.35\)/)).not.toBeNull()
		expect(css.match(/--shadow-modal:\s*0 16px 48px rgba\(0,\s*0,\s*0,\s*0?\.4\)/)).not.toBeNull()
		expect(css.match(/--radius-popover:\s*12px/)).not.toBeNull()
	})

	it('ad-hoc shadows are gone from the stylesheet', () => {
		expect(css).not.toContain('0 14px 40px')
		expect(css).not.toContain('0 20px 56px')
		expect(css).not.toContain('0 12px 32px')
	})

	it('flyout and share surfaces reference the tokens', () => {
		expect(css).toContain('box-shadow: var(--shadow-popover)')
		expect(css).toContain('box-shadow: var(--shadow-modal)')
		expect(css).toContain('border-radius: var(--radius-popover)')
	})
})

// ── M1: tertiary text must clear WCAG AA on the page background ────────────
describe('--color-t3 contrast', () => {
	const lin = (v: number) => (v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4))
	const lum = (hex: string) => {
		const c = hex.replace('#', '')
		const [r, g, b] = [0, 2, 4].map((i) => lin(parseInt(c.slice(i, i + 2), 16) / 255))
		return 0.2126 * r + 0.7152 * g + 0.0722 * b
	}
	const ratio = (a: string, b: string) => {
		const [l1, l2] = [lum(a), lum(b)].sort((x, y) => y - x)
		return (l1 + 0.05) / (l2 + 0.05)
	}
	const t3Of = (block: string) => {
		const m = css.match(new RegExp(block.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '[^}]*--color-t3:\\s*(#[0-9A-Fa-f]{6})'))
		expect(m, `no --color-t3 found in ${block}`).not.toBeNull()
		return m![1]
	}

	it('dark t3 clears 4.5:1 on the dark page background', () => {
		expect(ratio(t3Of('@theme'), '#0B0F17')).toBeGreaterThanOrEqual(4.5)
	})

	it('light t3 clears 4.5:1 on the light page background', () => {
		expect(ratio(t3Of('[data-theme="light"]'), '#FAFAFA')).toBeGreaterThanOrEqual(4.5)
	})
})

// ── M11: tool bodies share the fenced-block overflow pattern (scroll, never
//    break identifiers mid-token) ────────────────────────────────────────────
describe('tool-body line strategy', () => {
	const recipes = fs.readFileSync(path.resolve(__dirname, 'styles/recipes.ts'), 'utf-8')

	it('the tool-body class scrolls horizontally and carries no word-breaker', () => {
		const m = recipes.match(/export const toolBody = tv\(\{\s*base:\s*'([^']*)'/)
		expect(m).not.toBeNull()
		const cls = m![1]
		expect(cls).toContain('overflow-x-auto')
		expect(cls).not.toMatch(/break-(all|words)/)
	})
})

// ── L-batch gates: danger token, motion tiers, hover washes, press tier ─────
describe('wui audit L-batch', () => {
	const walk = (dir: string): string[] =>
		fs.readdirSync(dir).flatMap((name) => {
			const p = path.join(dir, name)
			return fs.statSync(p).isDirectory() ? walk(p) : [p]
		})
	const srcFiles = walk(path.resolve(__dirname))
		.filter((f) => f.endsWith('.ts') && !f.endsWith('.test.ts'))
		.concat([path.resolve(__dirname, '../../../plugins/apps/ui.js')])

	it('L2: --color-danger exists in both themes with the documented hex', () => {
		expect(css).toMatch(/@theme[^}]*--color-danger:\s*#f85149/s)
		expect(css).toMatch(/\[data-theme="light"\][^}]*--color-danger:\s*#cf2229/s)
	})

	it('L2: both danger values clear WCAG AA small text on their surfaces', () => {
		const lin = (v: number) => (v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4))
		const lum = (hex: string) => {
			const c = hex.replace('#', '')
			const [r, g, b] = [0, 2, 4].map((i) => lin(parseInt(c.slice(i, i + 2), 16) / 255))
			return 0.2126 * r + 0.7152 * g + 0.0722 * b
		}
		const ratio = (a: string, b: string) => {
			const [l1, l2] = [lum(a), lum(b)].sort((x, y) => y - x)
			return (l1 + 0.05) / (l2 + 0.05)
		}
		// dark: glass-solid popover surface is ink2; light: the page itself
		expect(ratio('#f85149', '#0C1018')).toBeGreaterThanOrEqual(4.5)
		expect(ratio('#cf2229', '#FAFAFA')).toBeGreaterThanOrEqual(4.5)
	})

	it('L11: the three duration tiers are defined and every index.css transition duration rides one', () => {
		expect(css).toMatch(/--dur-fast:\s*120ms/)
		expect(css).toMatch(/--dur-normal:\s*200ms/)
		expect(css).toMatch(/--dur-slow:\s*300ms/)
		// Bare time tokens inside transition declarations must be the 0s
		// visibility-flip mechanism only — anything else is a zoo member.
		const offenders: string[] = []
		for (const m of css.matchAll(/transition:\s*([^;]+);/g)) {
			const v = m[1]
			if (v.trim() === 'none') continue
			for (const seg of v.split(',')) {
				for (const tok of seg.trim().split(/\s+/)) {
					if (/^\d+(?:\.\d+)?m?s$/.test(tok) && tok !== '0s') offenders.push(`${tok} in "${v.trim()}"`)
				}
			}
		}
		expect(offenders).toEqual([])
	})

	it('L11: Tailwind duration utilities in src collapse to the three tiers', () => {
		const tiers = new Set(['120', '200', '300'])
		const offenders: string[] = []
		for (const f of srcFiles) {
			const src = fs.readFileSync(f, 'utf-8')
			for (const m of src.matchAll(/duration-(\d+)\b/g)) {
				if (!tiers.has(m[1])) offenders.push(`${path.basename(f)}: duration-${m[1]}`)
			}
		}
		expect(offenders).toEqual([])
	})

	it('L12: hover washes ride the two ink tiers only (rows /30, compact /50)', () => {
		const offenders: string[] = []
		for (const f of srcFiles) {
			const src = fs.readFileSync(f, 'utf-8')
			// ink washes at any alpha other than 30/50, and raw-white washes
			// (invisible on the light theme), are off-ladder.
			if (/hover:bg-ink3\/(?!30\b|50\b)/.test(src)) offenders.push(`${path.basename(f)}: off-tier ink3 hover`)
			if (/hover:bg-white\//.test(src)) offenders.push(`${path.basename(f)}: raw white hover`)
		}
		expect(offenders).toEqual([])
	})

	it('L23: the press tier scales recipe buttons, guarded against translated controls', () => {
		expect(css).toMatch(/\.btn-press:not\(:disabled\):active:not\(\[class\*="translate"\]\)\s*\{\s*transform:\s*scale\(\.96\)/)
		expect(css).toMatch(/\.btn-press\s*\{[^}]*transition:[^}]*var\(--dur-fast\)/)
	})

	it('L6: rail flyout rows carry the 12px list-row text edge', () => {
		expect(css).toMatch(/\.rail-flyout-item\s*\{[^}]*padding:\s*6px 12px/)
	})
})
