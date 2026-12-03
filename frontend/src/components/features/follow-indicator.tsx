import { X } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { Button } from '@/components/ui/button'
import { cn } from '@/lib/utils'
import type { FollowStatus } from '@/lib/follow'

/** Compact follow indicator rendered inside the editor status bar so it never overlaps code, Markdown or Canvas. */
export function FollowIndicator({ status, name, onStop }: { status: FollowStatus; name: string; onStop: () => void }) {
  const { t } = useTranslation()
  const active = status === 'active'
  return (
    <div
      data-follow-status={status}
      role="status"
      aria-live="polite"
      className={cn(
        'follow-indicator inline-flex h-control-sm min-w-0 max-w-full items-center gap-1 rounded px-2 pr-0.5 text-xs leading-none',
        active
          ? 'bg-primary text-primary-foreground'
          : 'border border-dashed border-muted-foreground/60 bg-secondary text-secondary-foreground'
      )}
    >
      <span className="truncate">{t(`editor.follow.${status}`, { name })}</span>
      <Button
        variant="ghost"
        size="icon-sm"
        aria-label={t('editor.follow.stop')}
        title={t('editor.follow.stop')}
        className={cn(
          'shrink-0 [&_svg]:size-3.5',
          active
            ? 'text-primary-foreground hover:bg-primary-foreground/15 hover:text-primary-foreground'
            : 'text-secondary-foreground hover:bg-accent'
        )}
        onClick={onStop}
      >
        <X />
      </Button>
    </div>
  )
}
