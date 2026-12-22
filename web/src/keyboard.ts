import type { KeyboardEvent } from 'react'
import type { Input, Modifiers, View } from './protocol'

const namedKeys: Record<string, string> = {
  Escape: 'esc',
  Enter: 'enter',
  Tab: 'tab',
  Backspace: 'backspace',
  Delete: 'delete',
  ArrowUp: 'up',
  ArrowDown: 'down',
  ArrowLeft: 'left',
  ArrowRight: 'right',
  ' ': 'space',
  PageUp: 'pgup',
  PageDown: 'pgdown',
  Home: 'home',
  End: 'end',
  Insert: 'insert',
  CapsLock: 'capslock',
  NumLock: 'numlock',
  ScrollLock: 'scrolllock',
  ContextMenu: 'menu',
  Pause: 'pause',
  PrintScreen: 'printscreen',
}
const keypad: Record<string, string> = {
  NumpadEnter: 'kpenter',
  NumpadDecimal: 'kpperiod',
  NumpadAdd: 'kpplus',
  NumpadSubtract: 'kpminus',
  NumpadMultiply: 'kpmul',
  NumpadDivide: 'kpdiv',
  NumpadEqual: 'kpequal',
  NumpadComma: 'kpcomma',
}

function isPrintable(key: string) {
  return /^[\p{L}\p{M}\p{N}\p{P}\p{S} ]$/u.test(key)
}

function modifiers(e: Pick<KeyboardEvent, 'ctrlKey' | 'shiftKey' | 'metaKey' | 'altKey'>): Modifiers {
  return { ctrl: e.ctrlKey, shift: e.shiftKey, alt: e.altKey, super: e.metaKey }
}

export function keyboardInput(e: KeyboardEvent): Input | null {
  if (e.nativeEvent.isComposing || e.keyCode === 229) return null
  const release = e.type === 'keyup'
  const shortcut = e.ctrlKey || e.metaKey
  if ((shortcut && e.key.toLowerCase() === 'v') || (e.shiftKey && e.key === 'Insert')) return null
  if (shortcut && e.key.toLowerCase() === 'c' && window.getSelection()?.toString()) return null
  const printable = isPrintable(e.key)
  let key = namedKeys[e.key]
  if (/^F(?:[1-9]|[1-5]\d|6[0-3])$/.test(e.key)) key = e.key.toLowerCase()
  if (e.location === 3 && e.code.startsWith('Numpad')) {
    if (/^\d$/.test(e.key)) key = `kp${e.key}`
    else if (key && key !== 'enter') key = `kp${key}`
    else key = keypad[e.code]
  }
  if (!key && printable) key = /^[A-Z]$/.test(e.key) ? e.key.toLowerCase() : e.key
  if (!key) return null
  const altGraph = e.getModifierState('AltGraph')
  const text = !release && printable && (altGraph || (!shortcut && !e.altKey)) ? e.key : undefined
  const mods = altGraph ? { shift: e.shiftKey } : modifiers(e)
  return { kind: release ? 'key_release' : 'key', payload: { key, ...mods, text, repeat: e.repeat } }
}

// NOTE: Completions change the available commands, not the draft being edited.
export function editingDraft({ screen, panel }: View) {
  return panel.id === 'completions' ? screen.focus === 'dialog' : !panel.id && screen.focus === 'editor'
}

export function chatKeyAction(input: Input) {
  if (input.kind !== 'key' || input.payload.alt || input.payload.super) return
  const key = input.payload.key.replace(/^kp/, '').toLowerCase()
  if (input.payload.ctrl) {
    if (key === 'j' || key === 'k' || key === 'down' || key === 'end') return 'navigate'
    return
  }
  if (['up', 'down', 'pgup', 'pgdown', 'home', 'end', 'j', 'k', 'u', 'd', 'b', 'f', 'g'].includes(key))
    return 'navigate'
  if (['enter', 'space', ' ', 'c', 'y'].includes(key) || /^[1-9]$/.test(key)) return 'selection'
}

export function committedText(text: string, source: 'input' | 'composition'): Input {
  if (/[\p{Cc}]/u.test(text) || new TextEncoder().encode(text).length > 1024) {
    return { kind: 'paste', payload: { text } }
  }
  const key = source === 'input' && isPrintable(text) ? text : 'extended'
  return { kind: 'key', payload: { key, text } }
}
