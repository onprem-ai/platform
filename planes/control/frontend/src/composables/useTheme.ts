import { readonly, ref } from 'vue'

// One theme state for the whole app: the navigation menu toggles it, the toaster
// and the logos follow it. The choice is kept in localStorage under 'theme'.
const isDark = ref(false)

function apply(): void {
  document.documentElement.classList.toggle('dark', isDark.value)
}

/** Reads the saved choice, or the system preference when nothing is saved. */
function initTheme(): void {
  const savedTheme = localStorage.getItem('theme')
  isDark.value = savedTheme === 'dark'
    || (!savedTheme && globalThis.matchMedia('(prefers-color-scheme: dark)').matches)
  apply()
}

function toggleTheme(): void {
  isDark.value = !isDark.value
  apply()
  localStorage.setItem('theme', isDark.value ? 'dark' : 'light')
}

export function useTheme() {
  return { isDark: readonly(isDark), initTheme, toggleTheme }
}
