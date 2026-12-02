<template>
  <div ref="terminalContainer" class="xterm-container"></div>
</template>

<script setup lang="ts">
import { ref, onMounted, onUnmounted, watch } from 'vue'
import { Terminal } from 'xterm'
import { FitAddon } from 'xterm-addon-fit'
import 'xterm/css/xterm.css'

const props = defineProps<{
  /**
   * Plain text written into the terminal when it mounts or changes -- the
   * initial paint of a finished run, replayed before any live line arrives.
   * Everything after it arrives through the exposed writeLine/writeNotice, so
   * the terminal's incremental rendering (progress lines that overwrite
   * instead of scroll) is the caller's to drive line by line.
   */
  initialLines?: string[]
}>()

const terminalContainer = ref<HTMLDivElement | null>(null)
let terminal: Terminal | null = null
let fitAddon: FitAddon | null = null
let resizeObserver: ResizeObserver | null = null
let wroteInitialLines = false

const initTerminal = () => {
  if (!terminalContainer.value) return

  terminal = new Terminal({
    theme: {
      background: '#1a1a1a',
      foreground: '#22c55e',
      cursor: '#22c55e',
    },
    fontSize: 13,
    fontFamily: 'ui-monospace, SFMono-Regular, "SF Mono", Menlo, Monaco, Consolas, monospace',
    cursorBlink: false,
    disableStdin: true,
    convertEol: true,
  })

  fitAddon = new FitAddon()
  terminal.loadAddon(fitAddon)
  terminal.open(terminalContainer.value)
  fitAddon.fit()

  // Handle resize
  resizeObserver = new ResizeObserver(() => {
    fitAddon?.fit()
  })
  resizeObserver.observe(terminalContainer.value)
}

// One console line, with the rendering brain a console log carries: a
// progress line (a percentage with a bar) repaints the line it stands on --
// \r moves to the start, \x1b[K clears to the end -- because a terminal that
// scrolls every tick is unreadable; every other line gets a newline. ANSI
// escape sequences pass straight through: the producer kept them because
// this terminal renders them natively.
const writeLine = (line: string) => {
  if (!line) return
  const isProgressLine = /\d+%\s*\|/.test(line)
  if (isProgressLine) {
    terminal?.write('\r\x1b[K' + line)
  } else {
    terminal?.write(line + '\r\n')
  }
}

// A banner the operator must not miss: a reconnect, a gap, an interruption.
// One line, colored, standing out from the stream's own text.
const writeNotice = (line: string, color: 'green' | 'yellow' | 'red') => {
  const ansiColor = color === 'green' ? '32' : color === 'yellow' ? '33' : '31'
  terminal?.write(`\r\n\x1b[${ansiColor}m${line}\x1b[0m\r\n`)
}

const clear = () => {
  terminal?.clear()
}

const writeInitialLines = () => {
  if (wroteInitialLines || !props.initialLines) return
  wroteInitialLines = true
  for (const line of props.initialLines) {
    writeLine(line)
  }
}

// The initial lines can arrive after mount (a replay landing in the store
// behind a late fetch); watch for them once.
watch(
  () => props.initialLines,
  () => writeInitialLines(),
)

onMounted(() => {
  initTerminal()
  writeInitialLines()
})

onUnmounted(() => {
  resizeObserver?.disconnect()
  terminal?.dispose()
})

// Expose the write surface: the panel drives it.
defineExpose({
  clear,
  writeLine,
  writeNotice,
})
</script>

<style scoped>
.xterm-container {
  width: 100%;
  height: 100%;
}

.xterm-container :deep(.xterm) {
  padding: 8px;
}
</style>
