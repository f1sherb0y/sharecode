import { invoke } from '@tauri-apps/api/core'
import { listen } from '@tauri-apps/api/event'
import { getCurrentWindow } from '@tauri-apps/api/window'
import { create } from 'zustand'
import { persist } from 'zustand/middleware'
import { isDesktopClient } from './host'

export const isMacOSClient = isDesktopClient && navigator.userAgent.includes('Macintosh')

// No-ops outside a desktop host so the client UI can also be developed in a plain browser.
export const appWindow = {
  minimize: () => (isDesktopClient ? getCurrentWindow().minimize() : Promise.resolve()),
  // The macOS client is not maximizable (a zoomed borderless translucent window loses
  // its rounded frame and can disappear), so toggling is a no-op there.
  toggleMaximize: () => (isDesktopClient && !isMacOSClient ? getCurrentWindow().toggleMaximize() : Promise.resolve()),
  close: () => (isDesktopClient ? getCurrentWindow().close() : Promise.resolve()),
  // The native macOS query avoids Tao's borderless style-mask/resize feedback loop; on
  // macOS it is constant false because the window can never be maximized.
  isMaximized: () => (isDesktopClient && !isMacOSClient ? invoke<boolean>('client_is_maximized') : Promise.resolve(false)),
  setAlwaysOnTop: (onTop: boolean) => (isDesktopClient ? invoke<void>('client_set_pinned', { pinned: onTop }) : Promise.resolve()),
  setFocus: () => (isDesktopClient ? getCurrentWindow().setFocus() : Promise.resolve()),
  setTitle: (title: string) => {
    document.title = title
    return isDesktopClient ? getCurrentWindow().setTitle(title) : Promise.resolve()
  },
  onResized: (handler: () => void): Promise<() => void> =>
    isDesktopClient ? getCurrentWindow().onResized(handler) : Promise.resolve(() => {}),
}

// Text and background fade independently: a see-through background keeps what is behind the
// window visible while the text stays readable (see client.css for how each is applied).
export const MIN_TEXT_OPACITY = 0.3
export const MIN_BACKGROUND_OPACITY = 0.1

// New windows start with the recommended translucent appearance.
export const DEFAULT_TEXT_OPACITY = 0.9
export const DEFAULT_BACKGROUND_OPACITY = 0.65

// Alt+Shift+[ and ] move the background opacity by this much; the text opacity stays.
export const OPACITY_STEP = 0.1

export const OPACITY_PRESETS = [
  { id: 'opaque', text: 1, background: 1 },
  { id: 'recommended', text: DEFAULT_TEXT_OPACITY, background: DEFAULT_BACKGROUND_OPACITY },
] as const

// Rounded so that repeated steps land exactly on the slider's and presets' values.
const clamp = (value: number, min: number) => Math.round(Math.min(1, Math.max(min, value)) * 100) / 100

interface WindowPreferences {
  pinned: boolean
  textOpacity: number
  backgroundOpacity: number
  showShortcutWatermark: boolean
  setPinned: (pinned: boolean) => void
  setTextOpacity: (opacity: number) => void
  setBackgroundOpacity: (opacity: number) => void
  setOpacity: (text: number, background: number) => void
  setShowShortcutWatermark: (show: boolean) => void
  /** One Alt+Shift+[ (-1) or ] (1) step of the background opacity. */
  stepOpacity: (direction: number) => void
}

export const useWindowPreferences = create<WindowPreferences>()(
  persist(
    (set) => ({
      pinned: false,
      textOpacity: DEFAULT_TEXT_OPACITY,
      backgroundOpacity: DEFAULT_BACKGROUND_OPACITY,
      showShortcutWatermark: true,
      setPinned: (pinned) => set({ pinned }),
      setTextOpacity: (opacity) => set({ textOpacity: clamp(opacity, MIN_TEXT_OPACITY) }),
      setBackgroundOpacity: (opacity) => set({ backgroundOpacity: clamp(opacity, MIN_BACKGROUND_OPACITY) }),
      setOpacity: (text, background) =>
        set({ textOpacity: clamp(text, MIN_TEXT_OPACITY), backgroundOpacity: clamp(background, MIN_BACKGROUND_OPACITY) }),
      setShowShortcutWatermark: (showShortcutWatermark) => set({ showShortcutWatermark }),
      stepOpacity: (direction) =>
        set(({ backgroundOpacity }) => ({
          backgroundOpacity: clamp(backgroundOpacity + direction * OPACITY_STEP, MIN_BACKGROUND_OPACITY),
        })),
    }),
    {
      name: 'sharecode-client-window',
      version: 1,
      migrate: (persisted) => {
        const saved = {
          pinned: false,
          textOpacity: DEFAULT_TEXT_OPACITY,
          backgroundOpacity: DEFAULT_BACKGROUND_OPACITY,
          showShortcutWatermark: true,
          ...((persisted ?? {}) as Partial<Pick<WindowPreferences, 'pinned' | 'textOpacity' | 'backgroundOpacity' | 'showShortcutWatermark'>>),
        }
        // Upgrade the old stock appearance once, preserving custom slider settings.
        return saved.textOpacity === 1 && saved.backgroundOpacity === 1
          ? { ...saved, textOpacity: DEFAULT_TEXT_OPACITY, backgroundOpacity: DEFAULT_BACKGROUND_OPACITY }
          : saved
      },
      partialize: (state) => ({
        pinned: state.pinned,
        textOpacity: state.textOpacity,
        backgroundOpacity: state.backgroundOpacity,
        showShortcutWatermark: state.showShortcutWatermark,
      }),
    }
  )
)

/** What the native window does with itself; the three switches below drive it. */
export interface StealthState {
  /** Mouse pass-through. The macOS shortcut preserves existing keyboard focus. */
  clickThrough: boolean
  /** Requests capture exclusion on Windows (`WDA_EXCLUDEFROMCAPTURE`). */
  screenCaptureProtection: boolean
  /** No taskbar entry. The client deliberately has no tray icon either. */
  hideFromTaskbar: boolean
}

export interface HotkeyStatus {
  nativeListener: boolean
  globalShortcut: boolean
  permissionRequired: boolean
  error: string | null
}

interface StealthPreferences extends StealthState {
  hotkeyStatus: HotkeyStatus | null
  /** False until the native state has been read once, so the UI does not flash wrong values. */
  ready: boolean
  busy: boolean
  error: string | null
  setClickThrough: (enabled: boolean) => void
  setScreenCaptureProtection: (enabled: boolean) => void
  setHideFromTaskbar: (enabled: boolean) => void
  /** Pushes the current values to the native window. */
  apply: (changedField?: keyof StealthState) => Promise<void>
  /** Reads the native window back (after a shortcut changed it natively). */
  sync: () => Promise<void>
}

/**
 * The switches start from what a fresh install wants, then the window's real state wins: the
 * native side is the authority because the global shortcut changes it while this window cannot
 * take focus and therefore cannot handle the key itself.
 */
let nativeStealthEpoch = 0
let restoredMacPreferences = false

export const useStealthPreferences = create<StealthPreferences>()(
  persist(
    (set, get) => ({
      // Privacy and camouflage are on for a fresh install; click-through starts off because a
      // first-run client with it on cannot be operated without knowing the shortcut.
      clickThrough: false,
      screenCaptureProtection: true,
      hideFromTaskbar: true,
      hotkeyStatus: null,
      ready: false,
      busy: false,
      error: null,

      setClickThrough: (clickThrough) => {
        if (get().busy || !get().ready) return
        set({ clickThrough })
        void get().apply('clickThrough')
      },
      setScreenCaptureProtection: (screenCaptureProtection) => {
        if (get().busy || !get().ready) return
        set({ screenCaptureProtection })
        void get().apply('screenCaptureProtection')
      },
      setHideFromTaskbar: (hideFromTaskbar) => {
        if (get().busy || !get().ready) return
        set({ hideFromTaskbar })
        void get().apply('hideFromTaskbar')
      },

      apply: async (changedField) => {
        if (get().busy) return
        set({ busy: true, error: null })
        if (!isDesktopClient) {
          if (get().clickThrough) useWindowPreferences.setState({ pinned: true })
          set({ ready: true, busy: false })
          return
        }
        const { clickThrough, screenCaptureProtection, hideFromTaskbar } = get()
        const epoch = nativeStealthEpoch
        try {
          const state = await invoke<StealthState>('set_stealth_state', {
            clickThrough,
            screenCaptureProtection,
            hideFromTaskbar,
            ...(isMacOSClient ? { changedField } : {}),
          })
          if (isMacOSClient && epoch !== nativeStealthEpoch) return
          if (state.clickThrough) useWindowPreferences.setState({ pinned: true })
          set({ ...state, ready: true })
        } catch (error) {
          console.error('The client could not apply its camouflage settings:', error)
          await get().sync()
          set({ error: String(error) })
        } finally {
          set({ busy: false })
        }
      },

      sync: async () => {
        if (!isDesktopClient) {
          set({ ready: true })
          return
        }
        try {
          const epoch = nativeStealthEpoch
          const state = await invoke<StealthState>('get_stealth_state')
          if (isMacOSClient && epoch !== nativeStealthEpoch) return
          if (state.clickThrough) useWindowPreferences.setState({ pinned: true })
          set({ ...state, ready: true })
        } catch (error) {
          console.error('The client could not read its camouflage settings:', error)
          set({ ready: false, error: String(error) })
        }
      },
    }),
    {
      name: 'sharecode-client-stealth',
      // Startup applies these preferences, then reads back the actual native state.
      partialize: (state) => ({
        clickThrough: state.clickThrough,
        screenCaptureProtection: state.screenCaptureProtection,
        hideFromTaskbar: state.hideFromTaskbar,
      }),
    }
  )
)

/**
 * The shortcut is registered by the native client, so it works while the window takes no focus.
 * It changes the window itself and reports the result here; the store forwards that to the switch.
 */
export function watchStealthShortcut(): () => void {
  if (!isDesktopClient) {
    void useStealthPreferences.getState().apply()
    return () => {}
  }
  let stop: (() => void) | undefined
  let stopStatus: (() => void) | undefined
  let stopPin: (() => void) | undefined
  let stopOpacity: (() => void) | undefined
  let cancelled = false
  // macOS uses its revisioned status model and permission controls in hotkey.ts.
  if (!isMacOSClient) {
    void listen<HotkeyStatus>('sharecode:hotkey-status', (event) => {
      useStealthPreferences.setState({ hotkeyStatus: event.payload })
    }).then((unlisten) => {
      if (cancelled) void unlisten()
      else stopStatus = unlisten
    }).catch((error) => console.error('Failed to watch the hotkey status:', error))
    void invoke<HotkeyStatus>('get_hotkey_status').then((hotkeyStatus) => {
      useStealthPreferences.setState({ hotkeyStatus })
    }).catch((error) => console.error('Failed to read the hotkey status:', error))
  }
  void listen<boolean>('sharecode:pin-state', (event) => {
    useWindowPreferences.getState().setPinned(event.payload)
  }).then((unlisten) => {
    if (cancelled) unlisten()
    else stopPin = unlisten
  }).catch((error) => console.error('Failed to watch native pin shortcut:', error))
  void listen<number>('sharecode:opacity-step', (event) => {
    useWindowPreferences.getState().stepOpacity(event.payload)
  }).then((unlisten) => {
    if (cancelled) unlisten()
    else stopOpacity = unlisten
  }).catch((error) => console.error('Failed to watch native opacity shortcut:', error))
  void listen<StealthState>('sharecode:stealth-state', (event) => {
    if (cancelled) return
    nativeStealthEpoch++
    if (event.payload.clickThrough) useWindowPreferences.setState({ pinned: true })
    useStealthPreferences.setState({ ...event.payload, ready: true })
  })
    .then((unlisten) => {
      if (cancelled) unlisten()
      else {
        stop = unlisten
        // Subscribe before applying saved settings so no shortcut event is lost on launch.
        const { apply, sync } = useStealthPreferences.getState()
        if (isMacOSClient) {
          // React remounts or a late subscription must not replay stale saved click-through.
          if (restoredMacPreferences) void sync()
          else { restoredMacPreferences = true; void apply().then(sync) }
        } else void apply().then(sync)
      }
    })
    .catch((error) => console.error('Failed to watch the click-through shortcut:', error))
  return () => {
    cancelled = true
    stop?.()
    stopStatus?.()
    stopPin?.()
    stopOpacity?.()
  }
}
