import type { SVGProps } from 'react'

/** ShareCode's mark (matches src/assets/sharecode-logo.svg), inheriting currentColor for light and dark themes. */
export function ShareCodeLogo({ title, ...props }: SVGProps<SVGSVGElement> & { title?: string }) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 64 64"
      fill="none"
      role={title ? 'img' : undefined}
      aria-label={title}
      aria-hidden={title ? undefined : true}
      {...props}
    >
      {title && <title>{title}</title>}
      <path d="M6 13C6 8.58 9.58 5 14 5H35.5L24.5 51H14C9.58 51 6 47.42 6 43V13Z" fill="currentColor" />
      <path d="M39.5 13H50C54.42 13 58 16.58 58 21V51C58 55.42 54.42 59 50 59H28.5L39.5 13Z" fill="currentColor" fillOpacity="0.42" />
    </svg>
  )
}
