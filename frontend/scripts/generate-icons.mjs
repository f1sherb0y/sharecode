// Every logo file comes from src/assets/sharecode-logo.svg: the site's favicons and the icons the
// staff app and the customer client share (src-tauri/icons). Run after changing the logo:
//   node scripts/generate-icons.mjs
import { spawnSync } from 'node:child_process'
import { copyFileSync, existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import sharp from 'sharp'

const root = join(import.meta.dirname, '..')
const logo = readFileSync(join(root, 'src/assets/sharecode-logo.svg'), 'utf8')
const markMatch = logo.match(/<g id="mark">([\s\S]*?)<\/g>/)
if (!markMatch) throw new Error('sharecode-logo.svg is missing <g id="mark">')
const markInner = markMatch[1].trim()

const publicDir = join(root, 'public')
const iconsDir = join(root, 'src-tauri/icons')
const work = mkdtempSync(join(tmpdir(), 'sharecode-icons-'))

const SQUIRCLE_TILE = 'M63.94 32C63.94 21.17 64.86 9.25 59.81 4.19C54.75 -0.86 42.83 0.06 32 0.06C21.17 0.06 9.25 -0.86 4.19 4.19C-0.86 9.25 0.06 21.17 0.06 32C0.06 42.83 -0.86 54.75 4.19 59.81C9.25 64.86 21.17 63.94 32 63.94C42.83 63.94 54.75 64.86 59.81 59.81C64.86 54.75 63.94 42.83 63.94 32Z'
const SQUIRCLE_RIM = 'M63.44 32C63.44 21.34 64.35 9.61 59.37 4.63C54.39 -0.35 42.66 0.56 32 0.56C21.34 0.56 9.61 -0.35 4.63 4.63C-0.35 9.61 0.56 21.34 0.56 32C0.56 42.66 -0.35 54.39 4.63 59.37C9.61 64.35 21.34 63.44 32 63.44C42.66 63.44 54.39 64.35 59.37 59.37C64.35 54.39 63.44 42.66 63.44 32Z'

/** Rasterises a 64-unit SVG straight at the target pixel size from vectors. */
const render = (svg, size) => sharp(Buffer.from(svg), { density: (72 * size) / 64 }).resize(size, size).png().toBuffer()

/** Bare transparent mark with explicit ink colour (used for raster PNG favicons). */
function bareSvg(color) {
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" fill="none">${markInner.replaceAll('currentColor', color)}</svg>`
}

/** App-icon tile backdrop for OS shells (macOS Dock, Windows taskbar, iOS/Android home screen). */
function appTileSvg({ square = false } = {}) {
  const tile = square
    ? `<rect width="64" height="64" fill="url(#tile-bg)"/>`
    : `<path d="${SQUIRCLE_TILE}" fill="url(#tile-bg)"/><path d="${SQUIRCLE_RIM}" stroke="url(#tile-rim)"/>`
  const whiteMark = markInner
    .replaceAll('currentColor', '#FFFFFF')
    .replaceAll('fill-opacity=".42"', 'fill-opacity=".48"')
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" fill="none">
    <defs>
      <linearGradient id="tile-bg" x1="32" y1="0" x2="32" y2="64" gradientUnits="userSpaceOnUse">
        <stop stop-color="#1E1F23"/><stop offset="1" stop-color="#09090B"/>
      </linearGradient>
      <linearGradient id="tile-rim" x1="32" y1="0" x2="32" y2="64" gradientUnits="userSpaceOnUse">
        <stop stop-color="#fff" stop-opacity=".22"/><stop offset=".5" stop-color="#fff" stop-opacity=".04"/><stop offset="1" stop-color="#fff" stop-opacity=".1"/>
      </linearGradient>
    </defs>
    ${tile}
    <g transform="translate(32 32) scale(0.66) translate(-32 -32)">${whiteMark}</g>
  </svg>`
}

/** macOS draws app icons on Apple's grid: the shape 824 of 1024 px with a soft drop shadow. */
async function macCanvas() {
  const body = await render(appTileSvg(), 824)
  const silhouette = await sharp({ create: { width: 824, height: 824, channels: 3, background: '#000' } })
    .joinChannel(await sharp(body).extractChannel('alpha').linear(0.3, 0).toBuffer())
    .png()
    .toBuffer()
  const shadow = await sharp({ create: { width: 1024, height: 1024, channels: 4, background: '#0000' } })
    .composite([{ input: silhouette, left: 100, top: 110 }])
    .png()
    .toBuffer()
  return sharp(await sharp(shadow).blur(10).toBuffer()).composite([{ input: body, left: 100, top: 100 }]).png().toBuffer()
}

/** The Tauri CLI's icon set (real .ico and .icns) from a 1024 px source. */
function tauriIcons(png, name) {
  const source = join(work, `${name}.png`)
  writeFileSync(source, png)
  const out = join(work, name)
  const tauri = join(root, 'node_modules/.bin/tauri')
  const run = spawnSync(tauri, ['icon', source, '--output', out], { stdio: 'inherit' })
  if (run.status !== 0) throw new Error(`tauri icon failed (${run.status})`)
  return out
}

try {
  // Bare adaptive SVG favicon + bare PNG favicons.
  writeFileSync(join(publicDir, 'favicon.svg'), logo)
  for (const [name, size] of [['favicon-16x16.png', 16], ['favicon-32x32.png', 32]]) {
    writeFileSync(join(publicDir, name), await render(bareSvg('#18191D'), size))
  }
  // Home-screen / PWA icons need an opaque backdrop on iOS and Android launchers.
  writeFileSync(join(publicDir, 'apple-touch-icon.png'), await render(appTileSvg({ square: true }), 180))
  for (const [name, size] of [['android-chrome-192x192.png', 192], ['android-chrome-512x512.png', 512]]) {
    writeFileSync(join(publicDir, name), await render(appTileSvg(), size))
  }

  // Desktop app icons: squircle tile on macOS Apple grid (.icns) and edge-to-edge for Windows/Linux.
  const full = tauriIcons(await render(appTileSvg(), 1024), 'full')
  const mac = tauriIcons(await macCanvas(), 'mac')
  for (const name of readdirSync(iconsDir)) {
    const from = join(name === 'icon.icns' ? mac : full, name)
    if (!existsSync(from)) throw new Error(`tauri icon made no ${name}`)
    copyFileSync(from, join(iconsDir, name))
  }
  console.log(`Updated public/ favicons and ${readdirSync(iconsDir).length} files in src-tauri/icons`)
} finally {
  rmSync(work, { recursive: true, force: true })
}
