import { markRaw } from 'vue'
import ToastBody from './ToastBody.vue'

/** One button in a toast's button row. `primary` draws it as the toast's main
 * action; the others are drawn as secondary buttons. */
export interface ToastBodyButton {
  label: string
  onClick: () => void
  primary?: boolean
  /** Why the button cannot be used now; the button is drawn disabled with this as its
   * title, never left out. */
  unavailableReason?: string | null
}

/** What a toast's options carry for its message and its buttons. */
export interface ToastBodyOptions {
  description: typeof ToastBody
  componentProps: { text: string; buttons: ToastBodyButton[] }
}

/**
 * The options that draw a toast's message with a row of buttons below it.
 *
 * Spread into `toast.*(title, { ...toastBody(text, buttons) })` in place of
 * `description`, `action` and `cancel`: clicking these buttons runs them and
 * leaves the toast open, where the library's own `action` and `cancel` close it
 * (`cancel` always, `action` unless the handler prevents it). A toast closes
 * only through its close button, or on its own when it has a duration.
 */
export function toastBody(text: string, buttons: ToastBodyButton[]): ToastBodyOptions {
  return {
    description: markRaw(ToastBody),
    componentProps: { text, buttons },
  }
}
