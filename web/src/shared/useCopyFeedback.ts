import { useCallback, useEffect, useRef, useState } from 'react'
import { copyText } from './clipboard'
import type { NoticeType } from './notify'

type Notifier = (message: string, type?: NoticeType) => void

/**
 * Copies text with both a toast notification and a short-lived `copiedKey`
 * state so the clicked button can show an inline checkmark confirmation.
 */
export function useCopyFeedback(notify: Notifier, resetMs = 1600) {
  const [copiedKey, setCopiedKey] = useState('')
  const timerRef = useRef<number | null>(null)

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) window.clearTimeout(timerRef.current)
    }
  }, [])

  const copy = useCallback(async (value: string, key = '', successMessage = '复制成功') => {
    if (!value) {
      notify('没有可复制的内容', 'warning')
      return
    }
    try {
      await copyText(value)
      notify(successMessage, 'success')
      if (key) {
        setCopiedKey(key)
        if (timerRef.current !== null) window.clearTimeout(timerRef.current)
        timerRef.current = window.setTimeout(() => {
          setCopiedKey(curr => (curr === key ? '' : curr))
          timerRef.current = null
        }, resetMs)
      }
    } catch {
      notify('复制失败，请手动复制', 'danger')
    }
  }, [notify, resetMs])

  return { copiedKey, copy }
}
