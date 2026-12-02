import { createApp } from 'vue'
import { createPinia } from 'pinia'
import axios from 'axios'
import App from './App.vue'
import router from './router'
import './style.css'
import './styles/shimmer.css'
import { useAuthStore } from './stores'
import { installErrorReportToastInterceptor } from './utils/errorReportToast'
import { installFailureToastRouter } from './utils/error'
import { installCrashHandlers } from './utils/crashHandlers'

// Configure axios to include credentials (cookies) with all requests
axios.defaults.withCredentials = true

// Serialize array query params as repeated bare keys (key=a&key=b) instead of
// axios's default bracket form (key[]=a&key[]=b). FastAPI/Starlette's
// Query() for list[...] params only recognizes the repeated-key form, so the
// bracket form silently fails validation (e.g. gpu_indices[]=0 -> 422).
axios.defaults.paramsSerializer = { indexes: null }

const app = createApp(App)
const pinia = createPinia()

app.use(pinia)
app.use(router)

// Initialize auth store after pinia is available
const authStore = useAuthStore()

// Axios interceptor: a 401 outside the auth endpoints means the session is gone.
// Invalidating it closes the authentication gate (stores/auth.ts), which disconnects
// the live socket and shows the login page.
axios.interceptors.response.use(
  (response) => response,
  (error) => {
    if (error.response?.status === 401) {
      // Auth endpoints handle their own 401s (wrong password, not logged in yet).
      const url: string = error.config?.url || ''
      if (!url.includes('/api/auth/')) {
        authStore.invalidateSession(`HTTP 401 from ${url}`)
      }
    }
    return Promise.reject(error)
  }
)

// Axios interceptor: an unexpected failure answers with an error report id. One
// persistent toast carries the error code and the complete message, copies both plus
// the id, and links to the report page. Registered after the 401 rule so a lost
// session is still handled first; a 401 never carries an error report body.
installErrorReportToastInterceptor(axios, router)
// Every other failure toast opens its report through the same router.
installFailureToastRouter(router)
// A crash in the page (a render, a handler, an unawaited promise) becomes an error
// report the person can send, with a toast naming its id.
installCrashHandlers(app, router)

// Fetch user info on app start. ensureInitialized() shares its in-flight
// request with the router authentication guard, so this and the guard's
// call on the first navigation result in a single /api/auth/me request.
authStore.ensureInitialized()

app.mount('#app')
