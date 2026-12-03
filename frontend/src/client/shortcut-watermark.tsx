import { useTranslation } from 'react-i18next'
import { isMacOSClient } from './window'

const SHORTCUT_ITEMS = [
  { key: 'H', labelKey: 'client.watermark.hide' },
  { key: 'F', labelKey: 'client.watermark.clickThrough' },
  { key: 'T', labelKey: 'client.watermark.pin' },
  { key: '↑↓←→', labelKey: 'client.watermark.move' },
  { key: '[ / ]', labelKey: 'client.watermark.opacity' },
  { key: 'Q', labelKey: 'client.watermark.quit' },
] as const

/** Faint, non-interactive shortcut reference shown in the desktop client room background. */
export function ShortcutWatermark() {
  const { t } = useTranslation()
  const prefix = isMacOSClient ? 'Option + Shift' : 'Alt + Shift'

  return (
    <div className="client-room-watermark" aria-hidden="true" data-testid="client-shortcut-watermark">
      <dl className="client-room-watermark-list">
        {SHORTCUT_ITEMS.map(({ key, labelKey }) => (
          <div key={key} className="client-room-watermark-row">
            <dt className="client-room-watermark-key">{`${prefix} + ${key}`}</dt>
            <dd className="client-room-watermark-label">{t(labelKey)}</dd>
          </div>
        ))}
      </dl>
    </div>
  )
}
