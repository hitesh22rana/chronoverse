import { clsx, type ClassValue } from "clsx"
import { twMerge } from "tailwind-merge"

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

export function formatSeconds(totalSeconds: number): string {
  if (!totalSeconds) return "0s"
  const hours = Math.floor(totalSeconds / 3600)
  const minutes = Math.floor((totalSeconds % 3600) / 60)
  const seconds = totalSeconds % 60
  const parts: string[] = []
  if (hours) parts.push(`${hours}h`)
  if (minutes) parts.push(`${minutes}m`)
  if (seconds || parts.length === 0) parts.push(`${seconds}s`)
  return parts.join(" ")
}

export function formatMilliseconds(totalMilliseconds: number): string {
  if (!Number.isFinite(totalMilliseconds)) return "0s"
  const rounded = Math.round(totalMilliseconds)
  if (rounded <= 0) return "0s"
  if (rounded < 1000) return `${rounded}ms`
  return formatSeconds(Math.round(rounded / 1000))
}

export const jsonRegex = /\{[^{}]*(?:\{[^{}]*\}[^{}]*)*\}/g
