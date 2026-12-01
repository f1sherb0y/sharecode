import * as Y from 'yjs'
import type { Language } from '../types'

export type PlaybackView = 'editor' | 'canvas'
export interface TimedUpdate { timestampMs: number; update: Uint8Array }
export interface LanguageChange { timestampMs: number; language: Language }
export interface ReplayOptions {
  initialLanguage?: Language | null
  fallbackLanguage?: Language
  languageChanges?: readonly LanguageChange[]
}
export interface ReplaySnapshot {
  doc: Y.Doc
  language: Language
  view: PlaybackView
  cursor: number
}

const VALID_LANGUAGES = new Set<string>([
  'javascript', 'typescript', 'python', 'java', 'c', 'cpp', 'rust', 'go', 'php', 'markdown', 'verilog',
])
function asLanguage(value: unknown): Language | null {
  return typeof value === 'string' && VALID_LANGUAGES.has(value) ? (value as Language) : null
}

// Forward playback applies each delta once. Seeking backward rebuilds once;
// code, rich text and canvas all read the same document at the same timestamp.
export class DocumentReplay {
  doc!: Y.Doc
  private cursor = 0
  private languageCursor = 0
  private timestamp = -Infinity
  private currentLanguage: Language
  private currentView: PlaybackView = 'editor'
  private readonly initialLanguage: Language
  private readonly languageChanges: readonly LanguageChange[]

  // Per-update observation flags updated synchronously inside Y.applyUpdate.
  private touchedCode = false
  private touchedMarkdown = false
  private touchedCanvas = false
  private touchedMetaLanguage = false

  constructor(private updates: readonly TimedUpdate[], options?: ReplayOptions) {
    this.initialLanguage =
      asLanguage(options?.initialLanguage) ??
      asLanguage(options?.fallbackLanguage) ??
      'javascript'
    this.currentLanguage = this.initialLanguage
    this.languageChanges = (options?.languageChanges ?? [])
      .filter((c) => Number.isFinite(c.timestampMs) && VALID_LANGUAGES.has(c.language))
      .slice()
      .sort((a, b) => a.timestampMs - b.timestampMs)
    this.initDoc()
  }

  private initDoc() {
    const doc = new Y.Doc()
    doc.getText('codemirror').observe(() => { this.touchedCode = true })
    doc.getXmlFragment('prosemirror').observeDeep(() => { this.touchedMarkdown = true })
    doc.getMap('meta').observe((event) => {
      if (event.keysChanged.has('language')) this.touchedMetaLanguage = true
    })
    doc.getMap('canvas-elements').observe(() => { this.touchedCanvas = true })
    doc.getMap('canvas-paths').observeDeep(() => { this.touchedCanvas = true })
    doc.getMap('canvas-files').observe(() => { this.touchedCanvas = true })
    doc.getMap('canvas-settings').observe(() => { this.touchedCanvas = true })
    this.doc = doc
    this.cursor = 0
    this.languageCursor = 0
    this.timestamp = -Infinity
    this.currentLanguage = this.initialLanguage
    this.currentView = 'editor'
  }

  private applyUpdateAt(index: number) {
    this.touchedCode = false
    this.touchedMarkdown = false
    this.touchedCanvas = false
    this.touchedMetaLanguage = false
    Y.applyUpdate(this.doc, this.updates[index]!.update, 'playback')

    if (this.touchedMetaLanguage) {
      const lang = asLanguage(this.doc.getMap('meta').get('language'))
      if (lang) this.currentLanguage = lang
    } else if (this.touchedMarkdown && this.doc.getXmlFragment('prosemirror').length > 0 && this.currentLanguage !== 'markdown') {
      // Fallback when a read-only switch wrote no meta.language and no audit trail is available.
      this.currentLanguage = 'markdown'
    }

    if (this.touchedCanvas && !this.touchedCode && !this.touchedMarkdown && !this.touchedMetaLanguage) {
      this.currentView = 'canvas'
    } else if (this.touchedCode || this.touchedMarkdown || this.touchedMetaLanguage) {
      this.currentView = 'editor'
    } else if (this.touchedCanvas) {
      this.currentView = 'canvas'
    }
  }

  private applyLanguageChange(change: LanguageChange) {
    this.currentLanguage = change.language
    this.currentView = 'editor'
  }

  get language(): Language { return this.currentLanguage }
  get view(): PlaybackView { return this.currentView }

  seek(timestamp: number): Y.Doc {
    return this.seekState(timestamp).doc
  }

  seekState(timestamp: number): ReplaySnapshot {
    if (timestamp < this.timestamp) {
      this.doc.destroy()
      this.initDoc()
    }
    while (true) {
      const nextUpdate = this.cursor < this.updates.length ? this.updates[this.cursor]! : null
      const nextLang = this.languageCursor < this.languageChanges.length ? this.languageChanges[this.languageCursor]! : null
      const hasUpdate = nextUpdate !== null && nextUpdate.timestampMs <= timestamp
      const hasLang = nextLang !== null && nextLang.timestampMs <= timestamp
      if (!hasUpdate && !hasLang) break
      if (hasLang && (!hasUpdate || nextLang!.timestampMs <= nextUpdate!.timestampMs)) {
        this.applyLanguageChange(nextLang!)
        this.languageCursor++
      } else {
        this.applyUpdateAt(this.cursor++)
      }
    }
    this.timestamp = timestamp
    return {
      doc: this.doc,
      language: this.currentLanguage,
      view: this.currentView,
      cursor: this.cursor,
    }
  }

  destroy() { this.doc.destroy() }
}
