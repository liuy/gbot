// Built-in games: one module so the sidebar (list entries), the artifact
// sheet (title + panel chrome) and the rail flyout share one source. Icon
// strings are compile-time constants — innerHTML is safe ONLY under the
// BUILTIN_GAMES rule: any future icon sourced from config/network/plugin
// input must be sanitized first.
export const XHQ_PIECE = `<svg viewBox="0 0 24 24" width="16" height="16" aria-hidden="true"><circle cx="12" cy="12" r="10.5" fill="#D54F4F" stroke="#A03030" stroke-width="0.75"/><circle cx="12" cy="12" r="8.75" fill="none" stroke="#FFFFFF" stroke-width="0.5" opacity="0.3"/><text x="12" y="15.5" text-anchor="middle" font-size="10.5" font-weight="700" fill="#FFF5F2" font-family='"Kaiti SC","STKaiti","KaiTi",serif'>帅</text></svg>`

// titleKey: the i18n key every surface renders for this game (the id, not
// the title, stays the artifact key for URLs and docked-row highlighting).
export const BUILTIN_GAMES = [{ id: 'chess', titleKey: 'sidebarGameChess', icon: XHQ_PIECE }] as const

export type BuiltinGame = (typeof BUILTIN_GAMES)[number]

export const GAME_TITLE_KEYS: Record<string, BuiltinGame['titleKey']> = Object.fromEntries(
  BUILTIN_GAMES.map((g) => [g.id, g.titleKey]),
)

export const builtinGame = (name: string): BuiltinGame | undefined =>
  BUILTIN_GAMES.find((g) => g.id === name)
