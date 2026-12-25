import { useRef } from 'react'
import type { MouseEvent } from 'react'

/**
 * Props for a dialog backdrop that closes only on a click which both started
 * and ended on the backdrop itself. A browser fires `click` on the common
 * ancestor of the press and the release, so selecting text in a field and
 * letting go outside the dialog would otherwise count as a backdrop click.
 */
export function useBackdropClose(onClose: () => void) {
  // false once either end of the gesture was inside the dialog
  const onBackdrop = useRef(true)
  return {
    onMouseDownCapture: (e: MouseEvent) => { onBackdrop.current = e.target === e.currentTarget },
    onMouseUpCapture: (e: MouseEvent) => {
      if (e.target !== e.currentTarget) onBackdrop.current = false
    },
    // Capture phase: the dialog stops propagation of its own clicks, and those
    // have to reset the flag as well.
    onClickCapture: (e: MouseEvent) => {
      if (onBackdrop.current && e.target === e.currentTarget) onClose()
      onBackdrop.current = true
    },
  }
}
