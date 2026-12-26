import type { Item } from './protocol'

type Row =
  | { kind: 'message'; id: string; item: Item }
  | { kind: 'steps'; id: string; steps: Item[] }

export function hasMessage(item: Item) {
  return item.role !== 'tool' && !!(item.text || item.status || item.attachments?.length)
}

export function chatRows(items: Iterable<Item>): Row[] {
  const rows: Row[] = []
  for (const item of items) {
    if (item.role === 'tool' || item.thinking) {
      const previous = rows.at(-1)
      if (previous?.kind === 'steps') previous.steps.push(item)
      else rows.push({ kind: 'steps', id: `steps:${item.id}`, steps: [item] })
    }
    if (hasMessage(item)) rows.push({ kind: 'message', id: `message:${item.id}`, item })
  }
  return rows
}

export function summarizeSteps(steps: Item[], active = false) {
  let seconds = 0
  let tools = 0
  let failed = 0
  for (const item of steps) {
    if (item.role === 'tool') {
      tools++
      if (item.status === 'error') failed++
    } else seconds += item.thinking_seconds ?? 0
  }
  const parts = []
  if (steps.length > tools) {
    const last = steps.at(-1)!
    const thinking = active && last.thinking && !last.thinking_seconds
    parts.push(thinking ? 'Reasoning' : seconds ? `Thought for ${seconds}s` : 'Thought')
  }
  if (tools) parts.push(`${tools} ${tools === 1 ? 'tool' : 'tools'}`)
  if (failed) parts.push(`${failed} failed`)
  return parts.join(' · ')
}
