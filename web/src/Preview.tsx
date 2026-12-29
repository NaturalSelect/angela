import { useState } from 'react'
import { X } from 'lucide-react'
import { sessionTitles, type Item, type Panel, type Send, type View } from './protocol'
import { Workspace } from './Workspace'

type Session = { id: string; label: string; items: Item[] }
type Menu = 'commands' | 'session' | 'models' | 'agents' | 'rename' | 'delete'

const titles = {
  commands: 'Commands',
  ...sessionTitles,
  models: 'Switch model',
  agents: 'Switch agent',
}

const commands = [
  { id: 'session', label: '/sessions', description: 'Sessions' },
  { id: 'new', label: '/new', description: 'New session' },
  { id: 'models', label: '/model', description: 'Switch model' },
  { id: 'agents', label: '/agent', description: 'Switch agent' },
  { id: 'theme', label: '/theme', description: 'Indigo / Neutral' },
]

const sample: Session[] = [
  {
    id: 'mobile',
    label: 'Check the mobile command menu',
    items: [
      { id: '1', role: 'user', text: 'Can you check the command menu on mobile?' },
      { id: '2', role: 'assistant', text: 'I’ll look at the composer and workspace first.' },
      { id: '3', role: 'tool', tool: 'Read', target: 'web/src/Composer.tsx', status: 'success' },
      { id: '4', role: 'tool', tool: 'Read', target: 'web/src/Workspace.tsx', status: 'success' },
      {
        id: '5',
        role: 'assistant',
        text: 'Type `/` to see commands, or use `/sessions` to switch conversations.\n\nThis is a **local preview**. Messages stay in this tab and disappear when you exit.',
      },
    ],
  },
  {
    id: 'input',
    label: 'Keyboard shortcuts',
    items: [
      {
        id: '1',
        role: 'assistant',
        text: 'Use **Shift + Enter** for a new line. Press **Esc** to close a picker.',
      },
    ],
  },
  {
    id: 'tools',
    label: 'Review tool activity',
    items: [
      { id: '1', role: 'tool', tool: 'Bash', text: 'go test ./...', status: 'success' },
      { id: '2', role: 'assistant', text: 'Expand the tool above to review the command.' },
    ],
  },
]

export function Preview({ exit }: { exit: () => void }) {
  const [sessions, setSessions] = useState(sample)
  const [active, setActive] = useState(sample[0].id)
  const [menu, setMenu] = useState<Menu | ''>('')
  const [selected, setSelected] = useState(0)
  const [filter, setFilter] = useState('')
  const [draft, setDraft] = useState('')
  const [model, setModel] = useState('')
  const [agent, setAgent] = useState('')
  const [neutral, setNeutral] = useState(false)
  const [manual, setManual] = useState(true)
  const session = sessions.find((s) => s.id === active)!
  const editing = menu === 'rename' || menu === 'delete'
  const lists = {
    commands,
    session: sessions,
    models: ['Astra', 'Sol', 'Luna'].map((label) => ({ id: label, label })),
    agents: ['Coder', 'Explore', 'Plan'].map((label) => ({ id: label, label })),
  }
  const options = !menu
    ? []
    : editing
      ? sessions
      : lists[menu].filter((option) => option.label.toLowerCase().includes(filter.toLowerCase()))
  const panel: Panel = {
    id: editing ? 'session' : menu,
    title: menu ? titles[menu] : '',
    input: filter,
    cursor: [...filter].length,
    selected: options.length ? selected : -1,
    request_id: menu,
    options,
  }
  const lines = draft.split('\n')
  const view: View = {
    screen: {
      page: session.items.length ? 'chat' : 'landing',
      session_id: session.id,
      focus: menu ? 'dialog' : 'editor',
      permission_mode: manual ? 'manual' : 'auto-accept edits',
      sandbox: false,
      supports_images: false,
      busy: false,
      width: 0,
      height: 0,
    },
    activity: '',
    editor: {
      draft,
      line: lines.length - 1,
      column: [...lines.at(-1)!].length,
      shell_mode: false,
      attachment_count: 0,
    },
    panel,
    viewport: { items: session.items, follow: true, selected: '', offset: 0 },
    history: { pages: [], tail: session.items, status: 'ready' },
  }

  function open(next: Menu | '', input = '') {
    setMenu(next)
    setSelected(0)
    setFilter(input)
  }

  function switchTo(id: string) {
    setActive(id)
    setDraft('')
    open('')
  }

  function newSession(previous: Session[]) {
    const id = crypto.randomUUID()
    setSessions([{ id, label: 'New session', items: [] }, ...previous])
    switchTo(id)
  }

  function choose(index: number) {
    const option = options[index]
    if (!option || editing) return
    if (menu === 'session') return setSelected(index)
    if (menu === 'commands') {
      if (option.id === 'new') return newSession(sessions)
      if (option.id === 'session' || option.id === 'models' || option.id === 'agents') return open(option.id)
      setNeutral(!neutral)
    }
    if (menu === 'models') setModel(option.label)
    if (menu === 'agents') setAgent(option.label)
    open('')
  }

  function submit() {
    if (menu === 'session' && options[selected]) return switchTo(options[selected].id)
    if (menu === 'rename' && filter.trim()) {
      setSessions(sessions.map((s, i) => (i === selected ? { ...s, label: filter.trim() } : s)))
      return open('session')
    }
    if (menu) return choose(selected)
    if (!draft.trim()) return
    const items: Item[] = [
      ...session.items,
      { id: crypto.randomUUID(), role: 'user', text: draft },
      { id: crypto.randomUUID(), role: 'assistant', text: 'Preview only. No message was sent to a model.' },
    ]
    const label = session.items.length ? session.label : draft.trim().split('\n')[0]
    setSessions(sessions.map((s) => (s === session ? { ...s, items, label } : s)))
    setDraft('')
  }

  function insert(text: string) {
    if (menu) {
      if (!editing) setSelected(0)
      setFilter((value) => value + text)
    } else if (!draft && text.startsWith('/')) open('commands', text.slice(1))
    else setDraft((value) => value + text)
  }

  const send: Send = (input) => {
    if (input.kind === 'paste' && 'text' in input.payload) return insert(input.payload.text)
    if (input.kind !== 'key') return
    const { key, ctrl, shift, text } = input.payload
    if (key === 'esc') return open(editing ? 'session' : '')
    if (menu === 'delete') {
      if (key === 'n') return open('session')
      if (key !== 'y') return
      const remaining = sessions.filter((_, i) => i !== selected)
      if (!remaining.length) return newSession(remaining)
      setSessions(remaining)
      if (sessions[selected].id === active) return switchTo(remaining[0].id)
      return open('session')
    }
    if (ctrl && menu === 'session' && options[selected] && (key === 'r' || key === 'x')) {
      const target = options[selected]
      open(key === 'r' ? 'rename' : 'delete', key === 'r' ? target.label : '')
      return setSelected(sessions.findIndex((s) => s.id === target.id))
    }
    if (ctrl && key === 's') return open('session')
    if (ctrl && key === 'l') return open('models')
    if (ctrl && key === 'p') return open('commands')
    if (shift && key === 'tab') return setManual(!manual)
    if (!editing && options.length && (key === 'up' || key === 'down')) {
      const step = key === 'up' ? -1 : 1
      return setSelected((i) => (i + step + options.length) % options.length)
    }
    if (key === 'backspace') {
      if (menu && !filter && !editing) return open('')
      if (menu && !editing) setSelected(0)
      return (menu ? setFilter : setDraft)((value) => [...value].slice(0, -1).join(''))
    }
    if (key === 'enter' || key === 'kpenter') return shift && !menu ? insert('\n') : submit()
    if (text) insert(text)
  }

  return (
    <Workspace
      host="Local demo"
      view={view}
      send={send}
      preview={{ title: session.label, model, agent, neutral, choose }}
      disconnect={
        <button className="disconnect" aria-label="Exit preview" onClick={exit}>
          <X /> Exit
        </button>
      }
    />
  )
}
