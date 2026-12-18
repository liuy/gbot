import type { dict as enDict } from './locales/en'

// en is the source dictionary and the type truth: every other locale
// satisfies this shape. String entries widen to string (en's `as const`
// literals would forbid any translation); function entries keep en's
// signatures verbatim.
export type Dict = {
  [K in keyof typeof enDict]: (typeof enDict)[K] extends (...args: never[]) => unknown
    ? (typeof enDict)[K]
    : string
}

// Keys whose entries are plain strings, and keys with interpolation
// templates. Both are anchorable: static entries via data-i18n alone,
// interpolated ones with the numbers carried in data-i18n-arg.
type StringEntries = { [K in keyof Dict as Dict[K] extends string ? K : never]: never }
export type StaticKey = keyof StringEntries
type FnEntries = { [K in keyof Dict as Dict[K] extends (...args: never[]) => unknown ? K : never]: never }
type AnchorKey = StaticKey | keyof FnEntries

// Locale ids are locales/ file stems, discovered at runtime via the glob
// below. tsc cannot enumerate a directory (import.meta.glob keys type as
// plain string, not a literal union), so Locale cannot be the stem union —
// the tests glob the directory independently and lock the shipped set.
export type Locale = string

interface LocaleModule {
  dict: Dict
  endonym: string
}

const PATH_PREFIX = './locales/'
const PATH_SUFFIX = '.ts'

// eager: the registry must be populated before initLocale() runs at module
// scope below.
const modules = import.meta.glob('./locales/*.ts', { eager: true }) as Record<string, LocaleModule>

// Registered by file stem ('./locales/en.ts' → 'en') — dropping a new file
// into locales/ adds a language with zero further edits.
const locales: Record<Locale, LocaleModule> = {}
for (const [path, mod] of Object.entries(modules)) {
  locales[path.slice(PATH_PREFIX.length, path.length - PATH_SUFFIX.length)] = mod
}

// 'gbot-language' holds the user's PINNED locale (a registered stem). Absent
// (or holding anything else) means "auto" — resolve from navigator.language.
const STORAGE_KEY = 'gbot-language'

let cur: Locale = 'en'

export const setLocale = (l: Locale): void => {
  cur = l
  // <html lang> must follow the UI language — screen-reader voice, the
  // translate prompt, and CJK glyph selection all read it. documentElement
  // exists in every environment this runs in (browser + jsdom).
  document.documentElement.lang = l
}

export const currentLocale = (): Locale => cur

export interface LocaleOption {
  locale: Locale
  endonym: string
}

// Option list for pickers — endonyms ('简体中文', not "Chinese") per locale
// convention. Order follows the glob's sorted paths, so the segment renders
// the same order every build.
export function localeOptions(): LocaleOption[] {
  return Object.entries(locales).map(([locale, m]) => ({ locale, endonym: m.endonym }))
}

// Resolved at CALL time, not at import time — module evaluation order varies
// (chat.ts's transitive imports run before main.ts's body), so a const
// snapshot would bind before initLocale ever ran. Interpolation entries come
// back as functions: t('modelsCount')(3).
export function t<K extends keyof Dict>(key: K): Dict[K] {
  // An unregistered id can only arrive via a stray setLocale call — read the
  // source dictionary rather than crash; en is guaranteed present because
  // Dict's type import above fails the build without locales/en.ts.
  const m = locales[cur] ?? locales['en']
  return m.dict[key]
}

// Plural category for interpolated counts. en only ever needs one/other, but
// routing through Intl.PluralRules.select — instead of `n === 1` — is what
// lets a future multi-class locale (ru/ar/pl…) join by dropping in a
// dictionary, with zero call-site changes.
const pluralRulesCache = new Map<Locale, Intl.PluralRules>()
export function pluralCat(n: number): string {
  // Mirror t()'s en fallback: a stray setLocale must pluralize by en rules
  // rather than by whatever ICU's own fallback chain picks.
  const locale = locales[cur] !== undefined ? cur : 'en'
  let rules = pluralRulesCache.get(locale)
  if (rules === undefined) {
    rules = new Intl.PluralRules(locale)
    pluralRulesCache.set(locale, rules)
  }
  return rules.select(n)
}

// Lowercased stem view of the registry: BCP 47 tags are case-insensitive, so
// 'zh-tw' from the browser must resolve the 'zh-TW' file stem — but the
// returned Locale must be the real stem, hence a map back rather than a Set.
const lowerStems: Record<string, Locale> = {}
for (const l of Object.keys(locales)) lowerStems[l.toLowerCase()] = l

// Lookup can only truncate ('zh-Hant' walks down to 'zh', the Simplified
// dictionary) because subtags name no locale files — the one-line alias maps
// the script tag to the Traditional locale so script-only Accept-Language
// values land on the right script variant.
const ALIASES: Record<string, Locale> = { 'zh-hant': 'zh-TW' }

// RFC 4647 §3.4 Lookup: each candidate from navigator.languages (falling back
// to [navigator.language]) is progressively truncated from the right until a
// registered locale matches; the first candidate producing a match wins, and
// only a fully unmatched list falls back to en. Lookup — unlike filtering —
// guarantees a single best match per candidate, which is what a picker needs.
export const detectLocale = (): Locale => {
  const candidates = navigator.languages ?? (navigator.language ? [navigator.language] : [])
  for (const cand of candidates) {
    for (let tag = cand.toLowerCase(); tag; ) {
      const hit = ALIASES[tag] ?? lowerStems[tag]
      if (hit !== undefined) return hit
      const cut = tag.lastIndexOf('-')
      if (cut === -1) break
      tag = tag.slice(0, cut)
    }
  }
  return 'en'
}

// A pinned registered locale wins; a missing, empty, or unknown value means
// auto and falls back to navigator detection.
export function persistedLocale(): Locale | null {
  const v = localStorage.getItem(STORAGE_KEY)
  return v !== null && locales[v] !== undefined ? v : null
}

export function initLocale(): void {
  const persisted = persistedLocale()
  if (persisted) {
    setLocale(persisted)
    return
  }
  setLocale(detectLocale())
}

// setItem/removeItem rethrow on private-mode storage and quota exhaustion —
// the caller toasts; a silent catch would lose the user's choice. On success
// the live locale follows the write, so callers can retranslate the visible
// DOM in place instead of reloading.
export function saveLocale(l: Locale): void {
  localStorage.setItem(STORAGE_KEY, l)
  setLocale(l)
}

export function saveLocaleAuto(): void {
  localStorage.removeItem(STORAGE_KEY)
  setLocale(detectLocale())
}

// Swaps the text of every anchored node ([data-i18n]) to the active locale.
// Anchors carry static or interpolated keys; interpolated ones pair with
    // data-i18n-arg.
export function retranslate(root: ParentNode): void {
  for (const el of root.querySelectorAll('[data-i18n]')) {
    const key = el.getAttribute('data-i18n') as AnchorKey
    const val = t(key)
    if (typeof val === 'string') {
      el.textContent = val
      continue
    }
    // Interpolated entries carry their numbers on the element so the
    // retranslate pass can re-run the template (e.g. "3 models" ↔ "3个模型").
    // Without the arg the template cannot run — leave the node untouched
    // (stale-but-readable) rather than rendering "undefined".
    const argAttr = el.getAttribute('data-i18n-arg')
    if (argAttr === null) continue
    const args = argAttr.split(',').map(Number)
    el.textContent = (val as (...nums: number[]) => string)(...args)
  }

  // Placeholders are attributes, not text content: boot-resident inputs
  // (e.g. the header model search) carry data-i18n-placeholder so this same
  // pass swaps their placeholder alongside any anchored text.
  for (const el of root.querySelectorAll('[data-i18n-placeholder]')) {
    el.setAttribute('placeholder', t(el.getAttribute('data-i18n-placeholder') as StaticKey))
  }

  // Tooltips are attributes too: icon-only chips carry data-i18n-title so
  // a mid-session language switch refreshes them with the same pass.
  for (const el of root.querySelectorAll('[data-i18n-title]')) {
    el.setAttribute('title', t(el.getAttribute('data-i18n-title') as StaticKey))
  }
  // [data-tip] tooltips (styled, unlike the native title above) follow the
  // same switch via data-i18n-tip.
  for (const el of root.querySelectorAll('[data-i18n-tip]')) {
    el.setAttribute('data-tip', t(el.getAttribute('data-i18n-tip') as StaticKey))
  }
  // Aria-labels are attributes as well: icon-only buttons carry
  // data-i18n-aria so screen readers follow a mid-session language switch
  // instead of announcing the old locale until a page reload.
  for (const el of root.querySelectorAll('[data-i18n-aria]')) {
    el.setAttribute('aria-label', t(el.getAttribute('data-i18n-aria') as StaticKey))
  }
}

// Self-initialize at module scope: localStorage is synchronous, and every
// t() call happens later still (inside createChat), so import order cannot
// race this init and nothing renders in the wrong locale first.
initLocale()
