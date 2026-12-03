import { createContext, type ReactNode } from 'react'

/** Desktop client provides a faint background shortcut watermark for room views; web stays null. */
export const RoomWatermarkContext = createContext<ReactNode>(null)
