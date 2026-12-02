/**
 * The dotenv highlighting the code editor uses for `KEY=value` text: comments, the
 * variable name, the `=` and the value, quoted or not. Highlighting only: the control
 * plane reads the text, and its refusal names the line it could not read.
 */
import { StreamLanguage, type StringStream } from '@codemirror/language'

interface DotenvState {
  /** Where the line is: before the name, after it (expecting `=`), or in the value. */
  position: 'name' | 'separator' | 'value'
  /** The quote a value opened and has not closed, across lines. */
  openQuote: '"' | "'" | null
}

function readQuotedValue(stream: StringStream, state: DotenvState): string {
  const quote = state.openQuote
  let escaped = false
  while (!stream.eol()) {
    const character = stream.next()
    if (character === quote && !escaped) {
      state.openQuote = null
      return 'string'
    }
    escaped = !escaped && character === '\\'
  }
  return 'string'
}

export const dotenvLanguage = StreamLanguage.define<DotenvState>({
  name: 'dotenv',
  startState: () => ({ position: 'name', openQuote: null }),
  token(stream, state) {
    if (stream.sol() && state.openQuote === null) state.position = 'name'
    if (state.openQuote !== null) return readQuotedValue(stream, state)
    if (stream.eatSpace()) return null
    if (state.position === 'name') {
      if (stream.peek() === '#') {
        stream.skipToEnd()
        return 'comment'
      }
      if (stream.match(/^export\s+/)) return 'keyword'
      if (stream.match(/^[A-Za-z0-9_.\-[\]]+/)) {
        state.position = 'separator'
        return 'variableName'
      }
      stream.skipToEnd()
      return 'invalid'
    }
    if (state.position === 'separator') {
      if (stream.eat('=') || stream.eat(':')) {
        state.position = 'value'
        return 'operator'
      }
      stream.skipToEnd()
      return 'invalid'
    }
    const quote = stream.peek()
    if (quote === '"' || quote === "'") {
      stream.next()
      state.openQuote = quote
      return readQuotedValue(stream, state)
    }
    if (stream.match(/^ #.*/)) return 'comment'
    stream.match(/^(?:[^ ]| (?!#))*/)
    return 'string'
  },
  languageData: { commentTokens: { line: '#' } },
})
