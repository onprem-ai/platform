import { toast } from 'vue-sonner'

export const copyToClipboard = async (text: string, successMessage = 'Copied to clipboard'): Promise<void> => {
  // Try the async clipboard API first. It exists only in secure contexts (https, or
  // localhost), and can reject there too -- most often "Document is not focused" when
  // the click arrived through a dialog portal. The reason is logged rather than
  // swallowed: a copy that silently does nothing is indistinguishable from a broken
  // button, and the console line is what tells them apart.
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      toast.success(successMessage, { duration: 2000 })
      return
    } catch (error: unknown) {
      console.error('Clipboard API copy failed, falling back:', error)
    }
  }

  // Fallback for insecure origins (anything but localhost, until there is TLS) and
  // older browsers: set the DOCUMENT selection over an off-screen span and copy that.
  //
  // Deliberately no focus() anywhere. The old textarea approach focused a node appended
  // to document.body, and focus() is what killed it inside dialogs: every dialog in this
  // app runs a focus trap that listens for focusout and, when focus moves to anything
  // outside the dialog, synchronously pulls it back -- between the textarea's select()
  // and execCommand('copy'), leaving the copy with no selection to copy. A document
  // selection over a span moves no focus, fires no focusout, and no trap can see it.
  const selection = document.getSelection()
  const span = document.createElement('span')
  span.textContent = text
  span.setAttribute('readonly', '')
  span.style.position = 'fixed'
  span.style.top = '0'
  span.style.left = '-9999px'
  document.body.appendChild(span)

  const savedRanges: Range[] = []
  if (selection !== null) {
    for (let index = 0; index < selection.rangeCount; index += 1) {
      savedRanges.push(selection.getRangeAt(index))
    }
  }
  const range = document.createRange()
  range.selectNodeContents(span)
  selection?.removeAllRanges()
  selection?.addRange(range)

  const success = document.execCommand('copy')

  span.remove()
  selection?.removeAllRanges()
  // What the user had selected before the copy is theirs; put it back.
  for (const saved of savedRanges) {
    selection?.addRange(saved)
  }

  if (success) {
    toast.success(successMessage, { duration: 2000 })
  } else {
    console.error('Clipboard fallback copy failed: execCommand returned false')
    toast.error('Copy failed', {
      description: 'Select the code in the block and copy it with Ctrl+C.',
      duration: 5000,
    })
  }
}
