import { loadCanvasView, prepareEditorView } from '@/lib/editor-loaders'
import { translateError } from '@/i18n/errors'
import { type CSSProperties, useState, useEffect, useMemo, useRef, lazy, Suspense } from 'react'
import { useParams, useNavigate, useSearchParams } from 'react-router-dom'
import { useViewportHeight } from '@/hooks/use-viewport-height'
import { useTranslation } from 'react-i18next'
import { useQuery } from '@tanstack/react-query'
import { ArrowLeft, StickyNote, PanelRightClose } from 'lucide-react'
import type * as Monaco from 'monaco-editor'
import pako from 'pako'
import type * as Y from 'yjs'
import { DocumentReplay, type LanguageChange, type PlaybackView } from '@/lib/document-replay'
import { canViewRoomPlayback } from '@/lib/room-permissions'
import { PlaybackControls } from '@/components/features/playback-controls'
import { RoomViewSwitch } from '@/components/features/room-view-switch'
const CanvasView = lazy(() => loadCanvasView().then(m => ({ default: m.CanvasView })))
import {
  Button,
  Badge,
  Spinner,
} from '@/components/ui'
import { ThemeToggle } from '@/components/layout'
import { NotesView } from '@/components/features/notes-view'
import { api } from '@/api'
import { useAuthStore, useThemeStore, useFontStore } from '@/stores'
import { queryKeys } from '@/lib/query-keys'
import { fontFamilyStack } from '@/stores/font'
import { useCompactViewport } from '@/hooks'
import { cn, formatTime } from '@/lib/utils'
import { createMonacoEditorOptions, resolveMonacoLanguage } from '@/lib/monaco-config'
import { loadMonaco } from '@/lib/monaco-loader'
import { loadEditorFont, watchEditorFontMetrics } from '@/lib/editor-font'
import type { Editor } from '@milkdown/kit/core'
import type { Language, Room } from '@/types'

const PLAYBACK_SPEED_OPTIONS = [0.5, 1, 2, 5, 10] as const

function parsePlaybackSpeed(value: string | null): number {
  const numeric = Number(value)
  return PLAYBACK_SPEED_OPTIONS.includes(numeric as (typeof PLAYBACK_SPEED_OPTIONS)[number])
    ? numeric
    : 1
}

interface Update {
  id: string
  timestamp: string
  timestampMs: number
  update: Uint8Array
  userId: string | null
}

function base64ToUint8Array(base64: string): Uint8Array {
  const binaryString = atob(base64)
  const bytes = new Uint8Array(binaryString.length)
  for (let i = 0; i < binaryString.length; i++) {
    bytes[i] = binaryString.charCodeAt(i)
  }
  return bytes
}

function decompressUpdate(compressedBase64: string): Uint8Array {
  const compressed = base64ToUint8Array(compressedBase64)
  return pako.ungzip(compressed)
}

export function PlaybackPage() {
  const { roomId } = useParams<{ roomId: string }>()
  const navigate = useNavigate()
  const [searchParams, setSearchParams] = useSearchParams()
  const { t } = useTranslation()
  const viewportHeight = useViewportHeight()
  const { user } = useAuthStore()
  const { theme } = useThemeStore()
  const { font, fontSize } = useFontStore()
  const isCompactViewport = useCompactViewport()

  const view: PlaybackView = searchParams.get('view') === 'canvas' ? 'canvas' : 'editor'
  const [editorActivated, setEditorActivated] = useState(view === 'editor')
  useEffect(() => { if (view === 'editor') setEditorActivated(true) }, [view])
  const [room, setRoom] = useState<Room | null>(null)
  const [updates, setUpdates] = useState<Update[]>([])
  const [initialLanguage, setInitialLanguage] = useState<Language | null>(null)
  const [languageChanges, setLanguageChanges] = useState<LanguageChange[]>([])
  const playbackSpeed = parsePlaybackSpeed(searchParams.get('speed'))
  const [startMs, setStartMs] = useState(0)
  const [endMs, setEndMs] = useState(0)
  const [currentTimestamp, setCurrentTimestamp] = useState(0)
  const [isPlaying, setIsPlaying] = useState(false)
  const [isLoading, setIsLoading] = useState(true)
  const [error, setError] = useState('')
  const [showNotes, setShowNotes] = useState(false)
  const { data: notes = [] } = useQuery({
    queryKey: queryKeys.notes(roomId ?? ''),
    queryFn: async () => {
      if (!roomId) return []
      const { notes } = await api.getNotes(roomId)
      return notes
    },
    enabled: !!roomId,
  })

  const replay = useMemo(
    () => new DocumentReplay(updates, {
      initialLanguage,
      fallbackLanguage: room?.language,
      languageChanges,
    }),
    [updates, initialLanguage, room?.language, languageChanges],
  )
  useEffect(() => () => replay.destroy(), [replay])

  const replayResult = useMemo(() => {
    if (updates.length === 0) return { snapshot: null, failed: false }
    try {
      return { snapshot: replay.seekState(currentTimestamp), failed: false }
    } catch {
      return { snapshot: null, failed: true }
    }
  }, [replay, updates.length, currentTimestamp])
  useEffect(() => {
    if (replayResult.failed) setError(t('playback.loadFailed'))
  }, [replayResult.failed, t])

  const replayDoc: Y.Doc | null = replayResult.snapshot?.doc ?? null
  const activeLanguage: Language = replayResult.snapshot?.language ?? room?.language ?? 'javascript'
  const activeView: PlaybackView | null = replayResult.snapshot?.view ?? null
  const isMarkdown = activeLanguage === 'markdown'

  const replayDocRef = useRef<Y.Doc | null>(null)
  replayDocRef.current = replayDoc
  const activeLanguageRef = useRef<Language>(activeLanguage)
  activeLanguageRef.current = activeLanguage

  const hasExplicitViewRef = useRef(searchParams.has('view'))
  const lastAutoViewRef = useRef<PlaybackView | null>(null)
  useEffect(() => {
    lastAutoViewRef.current = null
  }, [replay])
  useEffect(() => {
    if (!activeView) return
    const previous = lastAutoViewRef.current
    if (previous === activeView) return
    lastAutoViewRef.current = activeView
    if (previous === null && hasExplicitViewRef.current) return
    if (activeView !== view) {
      setSearchParams(prev => {
        const next = new URLSearchParams(prev)
        next.set('view', activeView)
        return next
      }, { replace: true })
    }
  }, [activeView, view, setSearchParams])

  const editorRef = useRef<HTMLDivElement>(null)
  const monacoRef = useRef<typeof Monaco | null>(null)
  const playbackEditorRef = useRef<Monaco.editor.IStandaloneCodeEditor | null>(null)
  const playbackModelRef = useRef<Monaco.editor.ITextModel | null>(null)
  const [monacoActivated, setMonacoActivated] = useState(false)
  useEffect(() => {
    if (editorActivated && !isMarkdown && updates.length > 0) setMonacoActivated(true)
  }, [editorActivated, isMarkdown, updates.length])

  const markdownContainerRef = useRef<HTMLDivElement>(null)
  const markdownEditorRef = useRef<Editor | null>(null)
  const lastMarkdownRef = useRef<string | null>(null)
  const markdownRuntime = useRef<typeof import('@/lib/playback-markdown') | null>(null)

  useEffect(() => {
    const normalized = new URLSearchParams(searchParams)
    let changed = false

    if (normalized.get('speed') !== String(playbackSpeed)) {
      normalized.set('speed', String(playbackSpeed))
      changed = true
    }

    if (changed) {
      setSearchParams(normalized, { replace: true })
    }
  }, [searchParams, playbackSpeed, setSearchParams])

  useEffect(() => {
    if (startMs === 0 || endMs === 0) return
    const clamped = Math.min(endMs, Math.max(startMs, currentTimestamp))
    if (clamped !== currentTimestamp) {
      setCurrentTimestamp(clamped)
    }
  }, [startMs, endMs, currentTimestamp])

  // Load room and updates
  useEffect(() => {
    if (!roomId || !user) return

    let isCancelled = false

    const load = async () => {
      try {
        setIsLoading(true)
        setError('')
        setMonacoActivated(false)

        const { room } = await api.getRoom(roomId)
        if (isCancelled) return
        setRoom(room)

        if (!canViewRoomPlayback(user, room)) {
          setError(t('playback.accessDenied'))
          setIsLoading(false)
          return
        }

        const updatesData = await api.getPlaybackUpdates(roomId)
        if (isCancelled) return

        if (updatesData.updates.length === 0) {
          setError(t('playback.noData'))
          setIsLoading(false)
          return
        }

        const processedUpdates: Update[] = updatesData.updates.map((u) => ({
          id: u.id,
          timestamp: u.timestamp,
          timestampMs: new Date(u.timestamp).getTime(),
          update: decompressUpdate(u.update),
          userId: u.userId,
        }))

        const processedLanguageChanges: LanguageChange[] = (updatesData.languageChanges ?? []).map((change) => ({
          timestampMs: new Date(change.timestamp).getTime(),
          language: change.language,
        }))

        setInitialLanguage(updatesData.initialLanguage ?? null)
        setLanguageChanges(processedLanguageChanges)
        setUpdates(processedUpdates)
        const start = processedUpdates[0]!.timestampMs
        const end = processedUpdates[processedUpdates.length - 1]!.timestampMs
        setStartMs(start)
        setEndMs(end)
        setCurrentTimestamp(start)
        setIsLoading(false)
      } catch (err) {
        if (isCancelled) return
        if (err instanceof Error) {
          if (err.message === 'Access denied') {
            setError(t('playback.accessDenied'))
          } else if (err.message === 'Room has not ended yet') {
            setError(t('playback.notEnded'))
          } else {
            setError(err.message)
          }
        } else {
          setError(t('playback.loadFailed'))
        }
        setIsLoading(false)
      }
    }

    load()

    return () => {
      isCancelled = true
    }
  }, [roomId, user, t])

  // Initialize Monaco playback editor lazily the first time a code segment is viewed.
  // Keep it mounted (hidden during Markdown/Canvas segments) so switching back is instant.
  useEffect(() => {
    if (!monacoActivated || !room || !editorRef.current || playbackEditorRef.current) return
    if (updates.length === 0) return

    let cancelled = false
    let stopFontWatch: (() => void) | undefined

    try {
      loadMonaco().then((monaco) => {
        if (cancelled || !editorRef.current) return
        monacoRef.current = monaco
        stopFontWatch = watchEditorFontMetrics(() => monaco.editor.remeasureFonts())
        void loadEditorFont().then(() => {
          if (!cancelled) monaco.editor.remeasureFonts()
        }).catch(() => {})

        const initialText = replayDocRef.current?.getText('codemirror').toString() ?? ''
        const model = monaco.editor.createModel(
          initialText,
          resolveMonacoLanguage(activeLanguageRef.current),
        )
        model.setEOL(monaco.editor.EndOfLineSequence.LF)
        playbackModelRef.current = model

        const editor = monaco.editor.create(editorRef.current, {
          ...createMonacoEditorOptions({
            model,
            fontFamily: fontFamilyStack(font),
            fontSize,
            theme,
            readOnly: true,
          }),
        })

        playbackEditorRef.current = editor
      })
    } catch (err) {
      console.error('Failed to initialize playback editor:', err)
      setError('Failed to initialize playback editor')
    }

    return () => {
      cancelled = true
      stopFontWatch?.()
      playbackEditorRef.current?.dispose()
      playbackEditorRef.current = null
      playbackModelRef.current?.dispose()
      playbackModelRef.current = null
    }
  }, [monacoActivated, room, updates])

  // Initialize read-only Milkdown preview for markdown segments.
  // Reconstruct the canonical XML fragment, then serialize with the same schema as the
  // live editor (including mermaid diagrams and inline images) instead of
  // showing raw base64 data-URLs in a code editor.
  useEffect(() => {
    if (!editorActivated || !isMarkdown || !room || updates.length === 0) return
    if (!markdownContainerRef.current || markdownEditorRef.current) return

    let cancelled = false
    const container = markdownContainerRef.current

    let editor: Editor | undefined
    void import('@/lib/playback-markdown').then(async runtime => {
      if (cancelled) return
      markdownRuntime.current = runtime
      editor = runtime.createMarkdownPlayback(container)
      await editor.create()
      if (cancelled) { await editor.destroy(); return }
      return editor
    })
      .then((editor) => {
        if (!editor || cancelled) return
        markdownEditorRef.current = editor
        lastMarkdownRef.current = null
        if (!replayDocRef.current) return
        const text = markdownRuntime.current!.getMarkdown(replayDocRef.current, editor)
        markdownRuntime.current!.replaceMarkdown(editor, text)
        lastMarkdownRef.current = text
      })
      .catch((err) => {
        console.error('Failed to initialize markdown playback:', err)
      })

    return () => {
      cancelled = true
      void editor?.destroy()
      markdownEditorRef.current = null
      lastMarkdownRef.current = null
    }
  }, [editorActivated, isMarkdown, room, updates])

  // Cleanup
  useEffect(() => {
    return () => {
      playbackEditorRef.current?.dispose()
      playbackModelRef.current?.dispose()
    }
  }, [])

  // Update theme
  useEffect(() => {
    if (!monacoRef.current) return
    monacoRef.current.editor.setTheme(theme === 'dark' ? 'vs-dark' : 'vs')
  }, [theme])

  useEffect(() => {
    playbackEditorRef.current?.updateOptions({
      fontFamily: fontFamilyStack(font),
      fontSize,
    })
  }, [font, fontSize])

  // Re-layout Monaco after returning from Markdown or Canvas.
  useEffect(() => {
    if (view === 'editor' && !isMarkdown) {
      playbackEditorRef.current?.layout()
    }
  }, [view, isMarkdown])

  // Update content & syntax highlighting at timestamp
  useEffect(() => {
    if (updates.length === 0 || !replayDoc) return

    if (isMarkdown) {
      const editor = markdownEditorRef.current
      if (!editor || !markdownRuntime.current) return
      const text = markdownRuntime.current.getMarkdown(replayDoc, editor)
      if (text === lastMarkdownRef.current) return
      markdownRuntime.current.replaceMarkdown(editor, text)
      lastMarkdownRef.current = text
      return
    }

    if (playbackModelRef.current) {
      const newText = replayDoc.getText('codemirror').toString()
      const currentText = playbackModelRef.current.getValue()

      if (newText !== currentText) {
        playbackModelRef.current.pushEditOperations(
          [],
          [{ range: playbackModelRef.current.getFullModelRange(), text: newText }],
          () => null,
        )
      }
    }

    if (monacoRef.current && playbackModelRef.current) {
      monacoRef.current.editor.setModelLanguage(
        playbackModelRef.current,
        resolveMonacoLanguage(activeLanguage),
      )
    }
  }, [currentTimestamp, updates, replayDoc, isMarkdown, activeLanguage])

  // Auto-play
  useEffect(() => {
    if (!isPlaying || endMs === 0) return

    const interval = setInterval(() => {
      setCurrentTimestamp((t) => {
        const next = t + 100 * playbackSpeed
        if (next >= endMs) {
          setIsPlaying(false)
          return endMs
        }
        return next
      })
    }, 100)

    return () => clearInterval(interval)
  }, [isPlaying, playbackSpeed, endMs])

  if (isLoading) {
    return (
      <div className="flex items-center justify-center min-h-screen">
        <Spinner size="lg" />
      </div>
    )
  }

  if (error) {
    return (
      <div className="flex flex-col items-center justify-center min-h-screen gap-2">
        <p className="text-destructive">{translateError(error)}</p>
        <Button onClick={() => navigate('/rooms')}>{t('playback.backToRooms')}</Button>
      </div>
    )
  }

  return (
    <div
      className="playback-shell flex flex-col h-screen safe-x"
      style={{ height: viewportHeight }}
    >
      {/* Header */}
      <header
        className={cn(
          'flex items-center justify-between border-b bg-background shrink-0 gap-1',
          'h-9 px-1.5'
        )}
      >
        <div className="flex items-center gap-1 min-w-0">
          <Button
            variant="ghost"
            size="icon"
            aria-label={t('common.back')}
            onClick={() => navigate('/rooms')}
          >
            <ArrowLeft className="h-4 w-4" />
          </Button>
          <span
            className={cn(
              'font-medium truncate text-sm',
              isCompactViewport ? 'max-w-[140px]' : 'max-w-[240px]'
            )}
          >
            {room?.name}
          </span>
          <Badge
            variant="secondary"
            className={cn(
              'rounded-sm text-xs',
              isCompactViewport ? 'px-1 py-0 leading-5' : 'px-1 py-0'
            )}
          >
            {activeLanguage}
          </Badge>
        </div>
        <RoomViewSwitch onPrepare={target => prepareEditorView(target, isMarkdown)} value={view} onChange={value => setSearchParams(prev => { const next = new URLSearchParams(prev); next.set('view', value); return next }, { replace: true })} />
        <div className="flex items-center gap-1">
          <ThemeToggle />
          {room && <Button
            variant={showNotes ? 'secondary' : 'ghost'}
            size="icon"
            onClick={() => setShowNotes(!showNotes)}
            title={t('playback.notes')}
          >
            <StickyNote className="h-4 w-4" />
          </Button>}
        </div>
      </header>

      {/* Editor + Notes */}
      <div className="relative flex-1 flex overflow-hidden min-w-0">
        <div className="flex-1 overflow-hidden min-w-0">
          {monacoActivated && (
            <div ref={editorRef} className={view === 'editor' && !isMarkdown ? 'h-full w-full' : 'hidden'} />
          )}
          {editorActivated && isMarkdown && (
            // `.md-editor` wrapper reuses the live editor's typography & theme CSS
            <div className={view === 'canvas' ? 'hidden' : 'md-editor h-full w-full overflow-y-auto'} style={{ '--md-font-size': `${fontSize}px`, '--md-font-family': fontFamilyStack(font) } as CSSProperties}>
              <div translate="no" className="notranslate min-h-full" ref={markdownContainerRef} />
            </div>
          )}
          {view === 'canvas' && replayDoc && <Suspense fallback={<Spinner />}>
            <CanvasView key={replayDoc.guid} doc={replayDoc} canEdit={false} theme={theme} replay />
          </Suspense>}
        </div>

        {/* Notes panel */}
        {showNotes && roomId && room && (
          <div
            className={cn(
              'border-l bg-background flex flex-col',
              isCompactViewport
                ? 'absolute inset-y-0 right-0 z-10 w-[min(18rem,78vw)] shadow-lg'
                : 'w-64 shrink-0'
            )}
          >
            <div className="flex items-center justify-between px-2 py-1.5 border-b shrink-0">
              <div className="flex items-center gap-1">
                <StickyNote className="h-3.5 w-3.5 text-muted-foreground" />
                <span className="text-xs font-medium">{t('playback.notes')}</span>
                {notes.length > 0 && (
                  <Badge variant="secondary" className="text-[11px] px-1 py-0 h-4">{notes.length}</Badge>
                )}
              </div>
              <Button
                variant="ghost"
                size="icon-sm"
                aria-label={t('common.close')}
                onClick={() => setShowNotes(false)}
              >
                <PanelRightClose className="h-3.5 w-3.5" />
              </Button>
            </div>
            <div className="flex-1 overflow-hidden p-1.5">
              <NotesView roomId={roomId} readOnly />
            </div>
          </div>
        )}
      </div>

      {/* Playback controls */}
      <PlaybackControls startMs={startMs} endMs={endMs} currentTimestamp={currentTimestamp}
        playbackSpeed={playbackSpeed} isPlaying={isPlaying} updates={updates}
        timeLabel={`${formatTime(currentTimestamp)} / ${formatTime(endMs)}`}
        onSeek={setCurrentTimestamp} onPlayingChange={setIsPlaying}
        onSpeedChange={speed => { const next = new URLSearchParams(searchParams); next.set('speed', String(speed)); setSearchParams(next) }} />
    </div>
  )
}
