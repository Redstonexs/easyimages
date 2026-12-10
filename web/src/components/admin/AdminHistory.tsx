import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { Check, ChevronLeft, ChevronRight, Copy, Download, ExternalLink, ImageOff, Info, Loader2, Search, Trash2, X } from 'lucide-react'
import type { GalleryBootstrap, GalleryFile } from '@/types'
import type { NoticeType } from '@/shared/notify'
import { adminApi } from '@/shared/adminApi'
import { runBatchDelete, summarizeBatchDelete } from '@/shared/batchDelete'
import { isTextEntryTarget } from '@/shared/clipboardFiles'
import { applySelectionToggle } from '@/shared/selection'
import { fetchCached, getCached, invalidateCached, setCached } from '@/shared/swrCache'
import { useCopyFeedback } from '@/shared/useCopyFeedback'
import { useDelayedLoading } from '@/shared/useDelayedLoading'
import { useConfirmDialog } from '@/components/ConfirmDialog'
import { FadeImage } from '@/components/FadeImage'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'

function displayName(file: GalleryFile): string {
  return file.original_name || file.name
}

export default function AdminHistory({ onNotice }: { onNotice: (message: string, type?: NoticeType) => void }) {
  const { copiedKey, copy } = useCopyFeedback(onNotice)
  const { confirm, dialog: confirmDialog } = useConfirmDialog()

  const initialGallery = getCached<GalleryBootstrap>('admin:history:')
  const [loading, setLoading] = useState(!initialGallery)
  const [deleting, setDeleting] = useState(false)
  const [gallery, setGallery] = useState<GalleryBootstrap | null>(initialGallery ?? null)
  const [selectedImage, setSelectedImage] = useState<GalleryFile | null>(null)
  const [queryInput, setQueryInput] = useState(initialGallery?.q || '')
  const [selected, setSelected] = useState<Set<string>>(() => new Set())
  const lastSelectedRef = useRef<string | null>(null)
  const shiftHeldRef = useRef(false)
  const showInitialSkeleton = useDelayedLoading(loading && !gallery)

  const inflightRef = useRef<AbortController | null>(null)
  const galleryRef = useRef(gallery)
  galleryRef.current = gallery
  const queryRef = useRef(queryInput)
  queryRef.current = queryInput

  const load = useCallback(async (next: Partial<{ date: string; ext: string; q: string; num: number }> = {}) => {
    inflightRef.current?.abort()
    const controller = new AbortController()
    inflightRef.current = controller

    const current = galleryRef.current
    const params = new URLSearchParams()
    const date = next.date ?? current?.date
    const ext = next.ext ?? (current?.ext || current?.search)
    const q = next.q ?? current?.q
    if (date && date !== current?.today) params.set('date', date)
    if (ext) params.set('ext', ext)
    if (q) params.set('q', q)
    if (next.num && next.num > 0) params.set('num', String(next.num))

    const cacheKey = `admin:history:${params.toString()}`
    const cached = getCached<GalleryBootstrap>(cacheKey)
    if (cached) setGallery(cached)

    const typedQuery = queryRef.current
    setLoading(true)
    try {
      const payload = params.toString() === ''
        ? await fetchCached(cacheKey, () => adminApi.history(new URLSearchParams()), 5_000)
        : await adminApi.history(params, { signal: controller.signal })
      if (controller.signal.aborted) return
      setCached(cacheKey, payload)
      setGallery(payload)
      if (!next.num) {
        lastSelectedRef.current = null
        setSelected(new Set())
      }
      if (queryRef.current === typedQuery) setQueryInput(payload.q || '')
    } catch (error) {
      if (error instanceof Error && error.name === 'AbortError') return
      onNotice(error instanceof Error ? error.message : '加载失败', 'danger')
    } finally {
      if (inflightRef.current === controller) {
        inflightRef.current = null
        setLoading(false)
      }
    }
  }, [onNotice])

  useEffect(() => {
    void load()
    return () => inflightRef.current?.abort()
  }, [load])

  const activeDate = gallery?.date || ''
  const activeExt = gallery?.ext || gallery?.search || ''
  const files = gallery?.files || []
  const fileUrls = useMemo(() => files.map(file => file.url), [files])
  const selectedFiles = useMemo(() => files.filter(file => selected.has(file.url)), [files, selected])
  const allSelected = files.length > 0 && selectedFiles.length === files.length

  const previewIndex = useMemo(() => {
    if (!selectedImage) return -1
    return files.findIndex(file => file.url === selectedImage.url)
  }, [files, selectedImage])

  const stepPreview = useCallback((delta: number) => {
    if (files.length <= 1 || previewIndex < 0) return
    const nextIdx = (previewIndex + delta + files.length) % files.length
    setSelectedImage(files[nextIdx])
  }, [files, previewIndex])

  useEffect(() => {
    if (!selectedImage || files.length <= 1) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (isTextEntryTarget(event.target)) return
      if (event.key === 'ArrowLeft') {
        event.preventDefault()
        stepPreview(-1)
      } else if (event.key === 'ArrowRight') {
        event.preventDefault()
        stepPreview(1)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [selectedImage, files.length, stepPreview])

  function toggleFile(file: GalleryFile, shiftKey = false) {
    setSelected(prev => applySelectionToggle(prev, fileUrls, file.url, lastSelectedRef.current, shiftKey))
    lastSelectedRef.current = file.url
  }

  function toggleAll() {
    lastSelectedRef.current = null
    setSelected(allSelected ? new Set() : new Set(fileUrls))
  }

  async function removeOne(file: GalleryFile) {
    if (deleting) return
    const ok = await confirm({
      title: '永久删除图片？',
      description: `确认永久删除「${displayName(file)}」？此操作不可恢复。`,
      confirmLabel: '确认删除',
      destructive: true
    })
    if (!ok) return
    setDeleting(true)
    try {
      const result = await adminApi.deleteHistory(file.path)
      if (result.code === 200) {
        invalidateCached('admin:history:')
        invalidateCached('admin:filer:')
        invalidateCached('admin:chart')
        invalidateCached('admin:overview')
        invalidateCached('ws:images:')
        invalidateCached('ws:folders:')
        const latestFiles = galleryRef.current?.files ?? []
        const latestIdx = latestFiles.findIndex(item => item.url === file.url)
        const latestRemaining = latestIdx >= 0 ? latestFiles.filter(item => item.url !== file.url) : null
        setGallery(prev => {
          if (!prev) return prev
          const nextFiles = prev.files.filter(item => item.url !== file.url)
          const removedCount = prev.files.length - nextFiles.length
          if (removedCount === 0) return prev
          return {
            ...prev,
            total: Math.max(0, prev.total - removedCount),
            files: nextFiles
          }
        })
        setSelectedImage(curr => {
          if (!curr || curr.url !== file.url) return curr
          if (!latestRemaining || latestRemaining.length === 0) return null
          return latestRemaining[Math.min(latestIdx, latestRemaining.length - 1)]
        })
        setSelected(prev => {
          const next = new Set(prev)
          next.delete(file.url)
          return next
        })
        onNotice(result.msg || '删除成功', 'success')
      } else {
        onNotice(result.msg || '删除失败', 'danger')
      }
    } catch (error) {
      onNotice(error instanceof Error ? error.message : '删除失败', 'danger')
    } finally {
      setDeleting(false)
    }
  }

  async function removeSelected() {
    if (selectedFiles.length === 0 || deleting) return
    const ok = await confirm({
      title: `批量删除 ${selectedFiles.length} 张图片？`,
      description: '选中的图片将被永久删除且无法恢复。',
      confirmLabel: '确认批量删除',
      destructive: true
    })
    if (!ok) return

    setDeleting(true)
    try {
      const byUrl = new Map(selectedFiles.map(file => [file.url, file]))
      const outcome = await runBatchDelete(
        selectedFiles.map(file => file.url),
        async url => adminApi.deleteHistory(byUrl.get(url)!.path)
      )
      const deleted = new Set(outcome.succeeded)
      if (deleted.size > 0) {
        invalidateCached('admin:history:')
        invalidateCached('admin:filer:')
        invalidateCached('admin:chart')
        invalidateCached('admin:overview')
        invalidateCached('ws:images:')
        invalidateCached('ws:folders:')
      }
      setGallery(prev => {
        if (!prev) return prev
        const nextFiles = prev.files.filter(item => !deleted.has(item.url))
        const removedCount = prev.files.length - nextFiles.length
        if (removedCount === 0) return prev
        return {
          ...prev,
          total: Math.max(0, prev.total - removedCount),
          files: nextFiles
        }
      })
      setSelectedImage(curr => (curr && deleted.has(curr.url) ? null : curr))
      setSelected(prev => new Set([...prev].filter(url => !deleted.has(url))))
      const summary = summarizeBatchDelete(outcome)
      onNotice(summary.message, summary.type)
    } finally {
      setDeleting(false)
    }
  }

  if (loading && !gallery) {
    if (!showInitialSkeleton) return <div className="min-h-[360px]" aria-busy="true" />
    return (
      <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 lg:grid-cols-4">
        {Array.from({ length: 8 }).map((_, i) => <Skeleton key={i} className="aspect-[4/3] rounded-xl" />)}
      </div>
    )
  }

  if (!gallery) return null

  const isSelecting = selected.size > 0

  return (
    <div className="space-y-4">
      {confirmDialog}

      <Card className="relative gap-3 overflow-hidden p-4">
        {loading && <div className="loading-bar absolute inset-x-0 top-0" aria-hidden="true" />}
        <div className="flex flex-col gap-2.5 lg:flex-row lg:items-center lg:justify-between">
          <div className="no-scrollbar flex flex-nowrap items-center gap-1 overflow-x-auto pb-0.5 lg:pb-0">
            <Button
              type="button"
              size="xs"
              variant={activeDate === gallery.today ? 'secondary' : 'ghost'}
              className={`shrink-0 ${activeDate === gallery.today ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}`}
              onClick={() => void load({ date: gallery.today })}
            >
              今日
            </Button>
            <Button
              type="button"
              size="xs"
              variant={activeDate === gallery.yesterday ? 'secondary' : 'ghost'}
              className={`shrink-0 ${activeDate === gallery.yesterday ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}`}
              onClick={() => void load({ date: gallery.yesterday })}
            >
              昨日
            </Button>
            {gallery.date_links.map(link => (
              <Button
                key={link.date}
                type="button"
                size="xs"
                variant={activeDate === link.date ? 'secondary' : 'ghost'}
                className={`shrink-0 ${activeDate === link.date ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}`}
                onClick={() => void load({ date: link.date })}
              >
                {link.label}
              </Button>
            ))}
          </div>

          <div className="no-scrollbar flex shrink-0 flex-nowrap items-center gap-1 overflow-x-auto">
            <Button
              type="button"
              size="xs"
              variant={activeExt === '' ? 'secondary' : 'ghost'}
              className={`shrink-0 ${activeExt === '' ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}`}
              onClick={() => void load({ ext: '' })}
            >
              全部
            </Button>
            {gallery.extensions.map(ext => (
              <Button
                key={ext}
                type="button"
                size="xs"
                variant={activeExt === ext ? 'secondary' : 'ghost'}
                className={`shrink-0 font-mono uppercase ${activeExt === ext ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}`}
                onClick={() => void load({ ext })}
              >
                {ext}
              </Button>
            ))}
          </div>
        </div>

        <form
          role="search"
          onSubmit={event => {
            event.preventDefault()
            void load({ q: queryInput.trim() })
          }}
          className="flex flex-col gap-2 sm:flex-row"
        >
          <div className="relative flex-1">
            <Search className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input
              type="search"
              value={queryInput}
              onChange={e => setQueryInput(e.target.value)}
              placeholder="搜索原文件名或存储文件名"
              className="pl-9 pr-8"
            />
            {queryInput && (
              <button
                type="button"
                aria-label="清空搜索词"
                onClick={() => {
                  setQueryInput('')
                  if (gallery.q) void load({ q: '' })
                }}
                className="absolute top-1/2 right-2 grid size-6 -translate-y-1/2 place-items-center rounded text-muted-foreground hover:bg-muted hover:text-foreground cursor-pointer"
              >
                <X className="size-3.5" />
              </button>
            )}
          </div>
          <Button type="submit" disabled={loading} className="shrink-0">
            {loading && <Loader2 className="size-4 animate-spin" />}
            搜索
          </Button>
        </form>
      </Card>

      {files.length > 0 && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border bg-muted/40 px-3.5 py-2.5">
          <div className="flex items-center gap-3">
            <label className="flex items-center gap-2 text-sm font-medium cursor-pointer select-none">
              <Checkbox checked={allSelected} onCheckedChange={toggleAll} />
              <span>全选当前（{files.length}）</span>
            </label>
            <Badge variant="outline" className="font-mono text-[11px] font-normal tabular-nums">
              显示 {files.length} / {gallery.total} 张
            </Badge>
          </div>
          <span className="text-xs text-muted-foreground">
            支持 Shift 连选
          </span>
        </div>
      )}

      {files.length > 0 ? (
        <section className={`grid grid-cols-2 gap-4 transition-opacity duration-200 sm:grid-cols-3 lg:grid-cols-4 ${loading ? 'opacity-60' : 'opacity-100'}`}>
          {files.map(file => {
            const name = displayName(file)
            const isSelected = selected.has(file.url)
            return (
              <article
                key={file.url}
                className={`group relative flex flex-col overflow-hidden rounded-xl border bg-card transition-[border-color,box-shadow,transform] duration-200 ${
                  isSelected ? 'ring-2 ring-foreground' : 'hover:-translate-y-0.5 hover:border-foreground/30 hover:shadow-sm'
                }`}
              >
                <div
                  className="absolute top-2 left-2 z-10 rounded-md bg-background/90 p-1 shadow-xs backdrop-blur-xs"
                  onClick={event => event.stopPropagation()}
                >
                  <Checkbox
                    checked={isSelected}
                    aria-label={`选择 ${name}`}
                    onPointerDown={event => { shiftHeldRef.current = event.shiftKey }}
                    onCheckedChange={() => {
                      const shift = shiftHeldRef.current
                      shiftHeldRef.current = false
                      toggleFile(file, shift)
                    }}
                  />
                </div>

                <button
                  type="button"
                  onClick={event => {
                    if (isSelecting || event.shiftKey) {
                      toggleFile(file, event.shiftKey)
                      return
                    }
                    setSelectedImage(file)
                  }}
                  title={isSelecting ? '点击勾选（支持 Shift 连选），点击文件名查看详情' : `预览 ${name}`}
                  className="checker-well block aspect-[4/3] w-full overflow-hidden border-b cursor-pointer"
                >
                  <FadeImage
                    src={file.thumb_url}
                    alt={name}
                    fallbackLabel={name}
                    iconClassName="size-5"
                    className="h-full w-full object-cover transition-transform duration-300 group-hover:scale-[1.04]"
                  />
                </button>

                <div className="flex flex-1 flex-col justify-between gap-2 p-3">
                  <div className="min-w-0">
                    <button
                      type="button"
                      onClick={() => setSelectedImage(file)}
                      title={name}
                      className="block max-w-full truncate text-left text-sm font-medium text-foreground underline-offset-4 hover:underline cursor-pointer"
                    >
                      {name}
                    </button>
                    {file.original_name && (
                      <p className="truncate font-mono text-[11px] text-muted-foreground" title={file.name}>
                        {file.name}
                      </p>
                    )}
                  </div>
                  <div className="flex items-center justify-between gap-1 border-t pt-2">
                    <div className="flex items-center gap-0.5">
                      <Button
                        type="button"
                        size="xs"
                        variant="ghost"
                        className="h-6 px-1.5 text-[11px]"
                        onClick={() => void copy(file.url, `url-${file.url}`)}
                      >
                        {copiedKey === `url-${file.url}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                        {copiedKey === `url-${file.url}` ? '已复制' : '链接'}
                      </Button>
                      {file.webp_url && (
                        <Button
                          type="button"
                          size="xs"
                          variant="ghost"
                          className="h-6 px-1.5 text-[11px]"
                          onClick={() => void copy(file.webp_url!, `webp-${file.url}`, '已复制 WebP 链接')}
                        >
                          {copiedKey === `webp-${file.url}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                          {copiedKey === `webp-${file.url}` ? '已复制' : 'WebP'}
                        </Button>
                      )}
                    </div>
                    <Button
                      type="button"
                      size="icon-xs"
                      variant="destructive-ghost"
                      className="size-6 shrink-0"
                      disabled={deleting}
                      aria-label={`删除 ${name}`}
                      title="删除"
                      onClick={() => void removeOne(file)}
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  </div>
                </div>
              </article>
            )
          })}
        </section>
      ) : (
        <Card className="flex flex-col items-center justify-center gap-2 py-14 text-center">
          <ImageOff className="size-7 text-muted-foreground/60" />
          <p className="text-sm font-medium">{gallery.q ? '没有匹配的图片' : '该日期还没有上传图片'}</p>
        </Card>
      )}

      {gallery.total > files.length && (
        <div className="text-center">
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={loading}
            onClick={() => void load({ num: Math.min(500, files.length + Math.max(gallery.limit || 20, 40)) })}
          >
            {loading && <Loader2 className="size-3.5 animate-spin" />}
            加载更多（还有 {gallery.total - files.length} 张）
          </Button>
        </div>
      )}

      {selectedFiles.length > 0 && (
        <div className="sticky bottom-4 z-30 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-foreground/25 bg-card/95 px-4 py-3 text-xs shadow-lg backdrop-blur-md">
          <span className="font-medium tabular-nums">已选 {selectedFiles.length} 张</span>
          <div className="flex flex-wrap items-center gap-2">
            <Button
              type="button"
              size="xs"
              variant="outline"
              onClick={() => void copy(selectedFiles.map(file => file.url).join('\n'), 'batch-url', `已复制 ${selectedFiles.length} 条链接`)}
            >
              {copiedKey === 'batch-url' ? <Check className="size-3" /> : <Copy className="size-3" />}
              {copiedKey === 'batch-url' ? '已复制' : '复制链接'}
            </Button>
            <Button
              type="button"
              size="xs"
              variant="outline"
              onClick={() =>
                void copy(
                  selectedFiles.map(file => `![${displayName(file)}](${file.url})`).join('\n'),
                  'batch-md',
                  `已复制 ${selectedFiles.length} 条 Markdown`
                )
              }
            >
              {copiedKey === 'batch-md' ? <Check className="size-3" /> : <Copy className="size-3" />}
              {copiedKey === 'batch-md' ? '已复制' : 'Markdown'}
            </Button>
            <Button type="button" size="xs" variant="destructive" disabled={deleting} onClick={() => void removeSelected()}>
              {deleting ? <Loader2 className="size-3 animate-spin" /> : <Trash2 className="size-3" />}
              {deleting ? '删除中...' : '批量删除'}
            </Button>
            <Button
              type="button"
              size="xs"
              variant="ghost"
              onClick={() => {
                lastSelectedRef.current = null
                setSelected(new Set())
              }}
            >
              取消选择
            </Button>
          </div>
        </div>
      )}

      <Dialog open={Boolean(selectedImage)} onOpenChange={open => { if (!open) setSelectedImage(null) }}>
        <DialogContent className="sm:max-w-4xl p-4">
          {selectedImage && (
            <>
              <DialogHeader>
                <DialogTitle className="flex items-center gap-2 pr-8 text-sm font-medium">
                  <span className="truncate">{displayName(selectedImage)}</span>
                  {files.length > 1 && previewIndex >= 0 && (
                    <Badge variant="outline" className="shrink-0 font-mono text-[10px] font-normal tabular-nums">
                      {previewIndex + 1} / {files.length}
                    </Badge>
                  )}
                </DialogTitle>
                <DialogDescription className="truncate font-mono text-xs">{selectedImage.url}</DialogDescription>
              </DialogHeader>
              <div className="checker-well relative flex max-h-[72vh] min-h-[240px] items-center justify-center overflow-hidden rounded-lg border p-2">
                {files.length > 1 && (
                  <>
                    <Button
                      type="button"
                      size="icon-sm"
                      variant="secondary"
                      aria-label="上一张"
                      title="上一张 (←)"
                      onClick={() => stepPreview(-1)}
                      className="absolute left-2.5 top-1/2 z-10 -translate-y-1/2 rounded-full border bg-background/85 shadow-sm backdrop-blur-xs hover:bg-background"
                    >
                      <ChevronLeft className="size-4" />
                    </Button>
                    <Button
                      type="button"
                      size="icon-sm"
                      variant="secondary"
                      aria-label="下一张"
                      title="下一张 (→)"
                      onClick={() => stepPreview(1)}
                      className="absolute right-2.5 top-1/2 z-10 -translate-y-1/2 rounded-full border bg-background/85 shadow-sm backdrop-blur-xs hover:bg-background"
                    >
                      <ChevronRight className="size-4" />
                    </Button>
                  </>
                )}
                <FadeImage
                  key={selectedImage.url}
                  src={selectedImage.url}
                  alt={displayName(selectedImage)}
                  loading="eager"
                  className="max-h-[68vh] max-w-full rounded object-contain"
                />
              </div>
              <DialogFooter className="sm:justify-between">
                <Button
                  type="button"
                  size="sm"
                  variant="destructive-ghost"
                  disabled={deleting}
                  onClick={() => void removeOne(selectedImage)}
                >
                  {deleting ? <Loader2 className="size-3.5 animate-spin" /> : <Trash2 className="size-3.5" />}
                  删除
                </Button>
                <div className="flex flex-wrap items-center gap-2">
                  <Button type="button" size="sm" onClick={() => void copy(selectedImage.url, 'preview-url')}>
                    {copiedKey === 'preview-url' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                    {copiedKey === 'preview-url' ? '已复制' : '复制链接'}
                  </Button>
                  {selectedImage.webp_url && (
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      onClick={() => void copy(selectedImage.webp_url!, 'preview-webp', '已复制 WebP 链接')}
                    >
                      {copiedKey === 'preview-webp' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                      {copiedKey === 'preview-webp' ? '已复制' : '复制 WebP'}
                    </Button>
                  )}
                  <Button variant="outline" size="sm" asChild>
                    <a href={selectedImage.down_url}>
                      <Download className="size-3.5" />
                      下载
                    </a>
                  </Button>
                  <Button variant="outline" size="sm" asChild>
                    <a href={selectedImage.info_url} target="_blank" rel="noopener noreferrer">
                      <Info className="size-3.5" />
                      信息页
                    </a>
                  </Button>
                  <Button variant="outline" size="sm" asChild>
                    <a href={selectedImage.url} target="_blank" rel="noopener noreferrer">
                      <ExternalLink className="size-3.5" />
                      新窗口打开
                    </a>
                  </Button>
                </div>
              </DialogFooter>
            </>
          )}
        </DialogContent>
      </Dialog>
    </div>
  )
}
