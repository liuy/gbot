import type { ArtifactListItem } from './types'
import { createElement } from './dom'
import { renderIcon, type IconName } from './icons'
import { currentLocale } from './i18n'

// Compact relative-time unit suffixes per locale family, read at call time
// so callers keep the plain (unixMs) signature. en keeps the historical
// short units; zh/zh-TW use native unit chars. An unknown stem falls back
// to the en row (same rule as t()'s en fallback).
const REL_UNITS: Record<string, Record<string, string>> = {
  en: { now: 'now', s: 's', m: 'm', h: 'h', d: 'd', mo: 'mo', y: 'y' },
  zh: { now: '现在', s: '秒', m: '分', h: '小时', d: '天', mo: '个月', y: '年' },
  'zh-TW': { now: '現在', s: '秒', m: '分', h: '小時', d: '天', mo: '個月', y: '年' },
}

export function formatRelativeTime(unixMs: number): string {
  const u = REL_UNITS[currentLocale()] ?? REL_UNITS.en
  const diffMs = Date.now() - unixMs
  if (diffMs < 0) return u.now
  const sec = Math.floor(diffMs / 1000)
  if (sec < 60) return sec + u.s
  const min = Math.floor(sec / 60)
  if (min < 60) return min + u.m
  const hr = Math.floor(min / 60)
  if (hr < 24) return hr + u.h
  const day = Math.floor(hr / 24)
  if (day < 30) return day + u.d
  const mon = Math.floor(day / 30)
  if (mon < 12) return mon + u.mo
  return Math.floor(mon / 12) + u.y
}

// Extension-based file icon for artifact rows and document chips.
export const artifactIconFor = (name: string): IconName => {
  if (/\.(mp4|mov|webm)$/.test(name)) return 'film'
  if (/\.(png|jpe?g|gif|webp)$/.test(name)) return 'image'
  if (/\.(apk|zip|gz)$/.test(name)) return 'box'
  if (/\.html?$/.test(name)) return 'globe'
  return 'file'
}

const byMtimeDesc = (a: { name: string; mtime: number }, b: { name: string; mtime: number }) =>
  b.mtime - a.mtime || a.name.localeCompare(b.name)

// One artifacts-tree implementation for both surfaces (expanded nav + rail
// flyout): each mounts its own instance — a DOM node cannot live in two
// places — but the row anatomy, ordering and expansion can no longer drift.
export interface ArtifactTree {
  root: HTMLElement
  setItems: (items: ArtifactListItem[]) => void
}

// Tree order is strictly mtime desc at every level: a normalize pass gives
// each directory mtime = max of its children, then the whole level (files
// and folders mixed) sorts by mtime with a name tie-break — a folder row
// sits at its newest child's time position and its children render in
// place, sorted the same way recursively. Structure mirrors the approved
// demo (ui-artifacts-drill-demo.html norm/addRows). prefixLen skips the
// already-rendered path segments so items keep their full names — clicks
// need the full path, display needs the rest.
type ArtifactNode =
  | { file: ArtifactListItem; name: string; mtime: number }
  | { dir: string; name: string; mtime: number; kids: ArtifactNode[] }

const normalizeLevel = (items: ArtifactListItem[], prefixLen: number): ArtifactNode[] => {
  const nodes: ArtifactNode[] = []
  const dirs = new Map<string, ArtifactListItem[]>()
  for (const a of items) {
    const slash = a.name.indexOf('/', prefixLen)
    if (slash < 0) {
      nodes.push({ file: a, name: a.name.slice(prefixLen), mtime: a.mtime })
    } else {
      const dir = a.name.slice(prefixLen, slash)
      const group = dirs.get(dir)
      if (group) group.push(a)
      else dirs.set(dir, [a])
    }
  }
  for (const [dir, group] of dirs) {
    const kids = normalizeLevel(group, prefixLen + dir.length + 1)
    nodes.push({ dir, name: dir, mtime: Math.max(...kids.map((k) => k.mtime)), kids })
  }
  return nodes.sort(byMtimeDesc)
}

export function createArtifactTree(opts: {
  items: ArtifactListItem[]
  onOpen: (name: string) => void
}): ArtifactTree {
  const artifactRowClass =
    'artifact-row flex items-center gap-2 px-3 py-2 rounded-lg cursor-pointer hover:bg-ink3/30'

  const artifactFileRow = (a: ArtifactListItem, prefixLen: number, depth: number): HTMLElement => {
    const row = createElement('div', artifactRowClass + ' text-t2')
    // Full path, the name the pane opens by: the shell's docked-row
    // highlight keys on it exactly like data-plugin-row.
    row.setAttribute('data-artifact-row', a.name)
    if (depth > 0) row.style.paddingLeft = 26 + (depth - 1) * 18 + 'px'
    row.appendChild(
      renderIcon(artifactIconFor(a.name), { size: 16, className: 'shrink-0 text-t3' }),
    )
    const nameSpan = createElement('span', 'text-[13px] truncate flex-1')
    nameSpan.textContent = a.name.slice(prefixLen)
    const timeSpan = createElement('span', 'text-[10px] text-t3 shrink-0')
    timeSpan.textContent = formatRelativeTime(a.mtime)
    row.append(nameSpan, timeSpan)
    row.addEventListener('click', () => {
      opts.onOpen(a.name)
    })
    return row
  }

  const renderArtifactTree = (
    nodes: ArtifactNode[],
    prefixLen: number,
    depth: number,
    mount: HTMLElement,
  ) => {
    for (const node of nodes) {
      if ('file' in node) {
        mount.appendChild(artifactFileRow(node.file, prefixLen, depth))
        continue
      }
      const row = createElement('div', artifactRowClass + ' text-t1')
      row.setAttribute('data-artifact-dir', node.dir)
      if (depth > 0) row.style.paddingLeft = 26 + (depth - 1) * 18 + 'px'
      // Row anatomy: icon → name — no chevron. The trailing "/" on the name
      // already says "directory" (user ruling), so the expansion state rides
      // the icon itself: closed folder vs folder-open.
      const folderIcon = renderIcon('folder', { size: 16, className: 'shrink-0 text-t3' })
      const openIcon = renderIcon('folder-open', { size: 16, className: 'shrink-0 text-t3 hidden' })
      const nameSpan = createElement('span', 'text-[13px] truncate flex-1')
      nameSpan.textContent = node.dir + '/'
      const timeSpan = createElement('span', 'text-[10px] text-t3 shrink-0')
      timeSpan.textContent = formatRelativeTime(node.mtime)
      row.append(folderIcon, openIcon, nameSpan, timeSpan)
      // Expansion is DOM-local, kept over an explicit expanded-set: it is the
      // mechanism both surfaces already shipped, and setItems rebuilds the
      // whole tree on every refetch, so persisted open-state would not
      // survive it anyway. Instant toggle (no height animation) — no
      // max-height cap to clip.
      const children = createElement('div', 'hidden')
      renderArtifactTree(node.kids, prefixLen + node.dir.length + 1, depth + 1, children)
      row.addEventListener('click', () => {
        folderIcon.classList.toggle('hidden')
        openIcon.classList.toggle('hidden')
        children.classList.toggle('hidden')
      })
      const wrap = createElement('div', '')
      wrap.append(row, children)
      mount.appendChild(wrap)
    }
  }

  const root = createElement('div', '')
  const render = () => {
    root.replaceChildren()
    renderArtifactTree(normalizeLevel(opts.items, 0), 0, 0, root)
  }
  render()
  return {
    root,
    setItems: (items: ArtifactListItem[]) => {
      opts.items = items
      render()
    },
  }
}
