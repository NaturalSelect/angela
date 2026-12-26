import { useLayoutEffect, useRef, type ReactNode } from 'react'
import { X } from 'lucide-react'

export function Menu({
  label,
  trigger,
  disabled,
  children,
  footer,
}: {
  label: string
  trigger: ReactNode
  disabled?: boolean
  children: ReactNode
  footer?: ReactNode
}) {
  const menu = useRef<HTMLDialogElement>(null)
  const activation = useRef<EventTarget | null>(null)
  useLayoutEffect(() => {
    if (disabled) menu.current?.close()
  }, [disabled])
  return (
    <>
      <button
        className="menu-trigger"
        aria-label={label}
        disabled={disabled}
        aria-haspopup="dialog"
        onClick={() => menu.current?.showModal()}
      >
        {trigger}
      </button>
      <dialog
        className="menu"
        ref={menu}
        aria-label={label}
        onClick={(e) => {
          if (e.target === e.currentTarget) menu.current?.close()
        }}
        onKeyDown={(e) => {
          // NOTE: Restore terminal focus after keyup so the host gets neither half of a menu key.
          if (e.key === 'Enter') activation.current = e.target
          if (e.key === 'Escape' || e.key === 'Enter') e.preventDefault()
        }}
        onKeyUp={(e) => {
          if (e.key === 'Escape') menu.current?.close()
          if (e.key === 'Enter' && activation.current === e.target && e.target instanceof HTMLButtonElement)
            e.target.click()
          activation.current = null
        }}
      >
        <div className="row">
          <h2>{label}</h2>
          <button aria-label={`Close ${label.toLowerCase()}`} onClick={() => menu.current?.close()}>
            <X />
          </button>
        </div>
        <nav
          onClick={(e) => {
            if ((e.target as Element).closest('button')) menu.current?.close()
          }}
        >
          {children}
        </nav>
        {footer}
      </dialog>
    </>
  )
}
