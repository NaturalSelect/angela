import { memo, useState } from 'react'
import { Check, ChevronRight, CircleAlert, CircleSlash, LoaderCircle, Shield, Terminal } from 'lucide-react'
import type { Item } from './protocol'
import { hasMessage, summarizeSteps } from './rows'
import { SafeMarkdown } from './SafeMarkdown'

const toolStates = {
  success: [Check, 'Done'],
  running: [LoaderCircle, 'Running'],
  error: [CircleAlert, 'Failed'],
  awaiting_permission: [Shield, 'Awaiting permission'],
  canceled: [CircleSlash, 'Canceled'],
} as const

const Step = memo(function Step({ item, selected }: { item: Item; selected: boolean }) {
  const { id, text, status } = item
  if (item.role !== 'tool') {
    // NOTE: A split assistant message owns its terminal selection on the reply.
    const standalone = !hasMessage(item)
    return (
      <div className="thought" data-id={standalone ? id : undefined} aria-current={standalone && selected}>
        <SafeMarkdown text={item.thinking!} />
      </div>
    )
  }
  const [Icon, label] = toolStates[status as keyof typeof toolStates] ?? [Terminal, status]
  const pendingBash = item.tool === 'Bash' && (status === 'running' || status === 'awaiting_permission')
  return (
    <div className="tool" data-id={id} data-status={status} aria-current={selected}>
      <Icon className={status === 'running' ? 'spin' : undefined} />
      {item.tool}
      {item.target && <span>{item.target}</span>}
      {label && <small>{label}</small>}
      {text && pendingBash && !item.input_rewritten && <small>Original model request:</small>}
      {item.input_rewritten && <small>A hook changed the input. Original command:</small>}
      {text && <code className="plain">{text}</code>}
    </div>
  )
})

export function Steps({
  id,
  steps,
  selected,
  active,
  following,
}: {
  id: string
  steps: Item[]
  selected?: string
  active: boolean
  following: boolean
}) {
  const [manual, setManual] = useState<boolean>()
  const [autoOpen, setAutoOpen] = useState(active)
  // NOTE: Keep the text in place while the reader is scrolled back.
  if (following && autoOpen !== active) setAutoOpen(active)
  const pinned = steps.some((item) => item.id === selected || item.status === 'awaiting_permission')
  const expanded = pinned || (manual ?? autoOpen)
  return (
    <div className="steps" data-row={id}>
      <button
        className="step-summary"
        aria-expanded={expanded}
        disabled={pinned}
        onClick={() => setManual(!expanded)}
      >
        {summarizeSteps(steps, active)} <ChevronRight />
      </button>
      {expanded && (
        <div className="step-list">
          {steps.map((item) => (
            <Step key={item.id} item={item} selected={item.id === selected} />
          ))}
        </div>
      )}
    </div>
  )
}
