import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  ArrowUp,
  Check,
  ChevronLeft,
  ChevronRight,
  Copy,
  Download,
  ExternalLink,
  Folder,
  Inbox,
  Loader2,
  RefreshCw,
  Search,
  Trash2,
  X
} from 'lucide-react'
import type { AdminFileEntry, AdminFiler as AdminFilerData } from '@/types'
import type { NoticeType } from '@/shared/notify'
import { adminApi } from '@/shared/adminApi'
import { runBatchDelete, summarizeBatchDelete } from '@/shared/batchDelete'
import { isTextEntryTarget } from '@/shared/clipboardFiles'
import { formatSize } from '@/shared/format'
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
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'

function displayName(file: AdminFileEntry): string {
  return file.original_name || file.name
}

function fileExt(file: AdminFileEntry): string {
  return file.ext || file.name.split('.').pop()?.toUpperCase() || 'IMG'
}

function readInitialFilerPath(): string {
  if (typeof window === 'undefined') return ''
  return new URLSearchParams(window.location.search).get('path') || ''
}

function syncFilerPathURL(path: string, rootPath: string) {
  if (typeof window === 'undefined') return
  const url = new URL(window.location.href)
  if (!path || path === rootPath) url.searchParams.delete('path')
  else url.searchParams.set('path', path)
  window.history.replaceState(window.history.state, '', `${url.pathname}${url.search}`)
}

export default function AdminFiler({
  onNotice,
  onFilesChanged
}: {
  onNotice: (message: string, type?: NoticeType) => void
  onFilesChanged?: () => void
}) {
  const { copiedKey, copy } = useCopyFeedback(onNotice)
  const { confirm, dialog: confirmDialog } = useConfirmDialog()

  const initialPathRef = useRef<string | null>(null)
  if (initialPathRef.current === null) {
    initialPathRef.current = readInitialFilerPath()
  }
  const initialPath = initialPathRef.current
  const initialData = getCached<AdminFilerData>(`admin:filer:${initialPath}`)
  const [loading, setLoading] = useState(!initialData)
  const [deleting, setDeleting] = useState(false)
  const [data, setData] = useState<AdminFilerData | null>(initialData ?? null)
  const [queryInput, setQueryInput] = useState('')
  const [selectedImage, setSelectedImage] = useState<AdminFileEntry | null>(null)
  const [selected, setSelected] = useState<Set<string>>(() => new Set())
  const lastSelectedRef = useRef<string | null>(null)
  const shiftHeldRef = useRef(false)
  const showInitialSkeleton = useDelayedLoading(loading && !data)
  const inflightRef = useRef<AbortController | null>(null)

  const load = useCallback(async (path?: string, force = false) => {
    inflightRef.current?.abort()
    const controller = new AbortController()
    inflightRef.current = controller

    const params = new URLSearchParams()
    if (path) params.set('path', path)
    const cacheKey = `admin:filer:${path || ''}`
    const cached = !force ? getCached<AdminFilerData>(cacheKey) : undefined
    if (cached) setData(cached)
    setLoading(true)
    try {
      const payload = !force && !path
        ? await fetchCached(cacheKey, () => adminApi.filer(params, { signal: controller.signal }), 5_000)
        : await adminApi.filer(params, { signal: controller.signal })
      if (controller.signal.aborted) return
      payload.dirs = payload.dirs ?? []
      payload.files = payload.files ?? []
      setCached(cacheKey, payload)
      if (payload.path === payload.root_path) setCached('admin:filer:', payload)
      syncFilerPathURL(payload.path, payload.root_path)
      setData(payload)
      setQueryInput('')
      lastSelectedRef.current = null
      setSelected(new Set())
    } catch (error) {
      if (error instanceof Error && error.name === 'AbortError') return
      onNotice(error instanceof Error ? error.message : '加载目录失败', 'danger')
    } finally {
      if (inflightRef.current === controller) {
        inflightRef.current = null
        setLoading(false)
      }
    }
  }, [onNotice])

  useEffect(() => {
    void load(initialPath || undefined)
    return () => inflightRef.current?.abort()
  }, [load, initialPath])

  const breadcrumbs = useMemo(() => {
    if (!data) return []
    const rootNorm = data.root_path.replace(/^\/+|\/+$/g, '')
    const pathNorm = data.path.replace(/^\/+|\/+$/g, '')
    const rel = pathNorm === rootNorm
      ? ''
      : pathNorm.startsWith(`${rootNorm}/`)
        ? pathNorm.slice(rootNorm.length + 1)
        : pathNorm
    if (!rel) return []
    let cumulative = data.root_path.endsWith('/') ? data.root_path : `${data.root_path}/`
    return rel.split('/').filter(Boolean).map(segment => {
      cumulative += `${segment}/`
      return { label: segment, path: cumulative }
    })
  }, [data])

  const dirs = data?.dirs ?? []
  const files = data?.files ?? []

  const filteredFiles = useMemo(() => {
    const query = queryInput.trim().toLowerCase()
    if (!query) return files
    return files.filter(file =>
      [file.name, file.original_name, file.path, file.url, file.ext].some(value =>
        value?.toLowerCase().includes(query)
      )
    )
  }, [files, queryInput])

  const filteredUrls = useMemo(() => filteredFiles.map(file => file.url), [filteredFiles])
  const selectedFiles = useMemo(
    () => filteredFiles.filter(file => selected.has(file.url)),
    [filteredFiles, selected]
  )
  const selectedSize = useMemo(
    () => selectedFiles.reduce((sum, file) => sum + (file.size || 0), 0),
    [selectedFiles]
  )
  const allSelected = filteredFiles.length > 0 && selectedFiles.length === filteredFiles.length

  const previewIndex = useMemo(() => {
    if (!selectedImage) return -1
    return filteredFiles.findIndex(file => file.url === selectedImage.url)
  }, [filteredFiles, selectedImage])

  const stepPreview = useCallback((delta: number) => {
    if (filteredFiles.length <= 1 || previewIndex < 0) return
    const nextIdx = (previewIndex + delta + filteredFiles.length) % filteredFiles.length
    setSelectedImage(filteredFiles[nextIdx])
  }, [filteredFiles, previewIndex])

  useEffect(() => {
    if (!selectedImage || filteredFiles.length <= 1) return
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
  }, [selectedImage, filteredFiles.length, stepPreview])

  function toggleFile(file: AdminFileEntry, shiftKey = false) {
    setSelected(prev => applySelectionToggle(prev, filteredUrls, file.url, lastSelectedRef.current, shiftKey))
    lastSelectedRef.current = file.url
  }

  function toggleAll() {
    lastSelectedRef.current = null
    setSelected(allSelected ? new Set() : new Set(filteredUrls))
  }

  async function removeOne(file: AdminFileEntry) {
    if (deleting) return
    const ok = await confirm({
      title: '永久删除文件？',
      description: `确认永久删除「${displayName(file)}」？此操作不可恢复。`,
      confirmLabel: '确认删除',
      destructive: true
    })
    if (!ok) return
    setDeleting(true)
    try {
      const result = await adminApi.deleteFile(file.path)
      if (result.code === 200) {
        invalidateCached('admin:filer:')
        invalidateCached('admin:history:')
        invalidateCached('admin:chart')
        invalidateCached('admin:overview')
        invalidateCached('ws:images:')
        invalidateCached('ws:folders:')
        const currentIndex = filteredFiles.findIndex(item => item.url === file.url)
        const remainingFiltered = filteredFiles.filter(item => item.url !== file.url)
        setData(prev => (prev ? { ...prev, files: prev.files.filter(item => item.url !== file.url) } : prev))
        if (selectedImage?.url === file.url) {
          if (remainingFiltered.length === 0) setSelectedImage(null)
          else setSelectedImage(remainingFiltered[Math.min(currentIndex, remainingFiltered.length - 1)])
        }
        setSelected(prev => {
          const next = new Set(prev)
          next.delete(file.url)
          return next
        })
        onFilesChanged?.()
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
      title: `批量删除 ${selectedFiles.length} 个文件？`,
      description: `总计 ${formatSize(selectedSize)}，删除后无法恢复。`,
      confirmLabel: '确认批量删除',
      destructive: true
    })
    if (!ok) return

    setDeleting(true)
    try {
      const byUrl = new Map(selectedFiles.map(file => [file.url, file]))
      const outcome = await runBatchDelete(
        selectedFiles.map(file => file.url),
        async url => adminApi.deleteFile(byUrl.get(url)!.path)
      )
      const deleted = new Set(outcome.succeeded)
      if (deleted.size > 0) {
        invalidateCached('admin:filer:')
        invalidateCached('admin:history:')
        invalidateCached('admin:chart')
        invalidateCached('admin:overview')
        invalidateCached('ws:images:')
        invalidateCached('ws:folders:')
        onFilesChanged?.()
      }
      setData(prev => (prev ? { ...prev, files: prev.files.filter(item => !deleted.has(item.url)) } : prev))
      if (selectedImage && deleted.has(selectedImage.url)) setSelectedImage(null)
      setSelected(prev => new Set([...prev].filter(url => !deleted.has(url))))
      const summary = summarizeBatchDelete(outcome)
      onNotice(summary.message, summary.type)
    } finally {
      setDeleting(false)
    }
  }

  if (loading && !data) {
    if (!showInitialSkeleton) return <div className="min-h-[420px]" aria-busy="true" />
    return <Skeleton className="h-[520px] rounded-xl" />
  }

  if (!data) return null

  return (
    <div className="space-y-4">
      {confirmDialog}

      <Card className="relative overflow-hidden gap-0 py-0">
        {loading && <div className="loading-bar absolute inset-x-0 top-0 z-10" aria-hidden="true" />}
        <div className="flex flex-wrap items-center justify-between gap-3 border-b bg-muted/30 px-4 py-3">
          <nav className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto" aria-label="文件路径">
            <Button
              type="button"
              size="xs"
              variant={data.path === data.root_path ? 'secondary' : 'ghost'}
              className={data.path === data.root_path ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}
              onClick={() => void load(data.root_path)}
            >
              根目录
            </Button>
            {breadcrumbs.map(crumb => (
              <div key={crumb.path} className="flex items-center gap-1 shrink-0">
                <ChevronRight className="size-3.5 text-muted-foreground" />
                <Button
                  type="button"
                  size="xs"
                  variant={crumb.path === data.path ? 'secondary' : 'ghost'}
                  className={`font-mono ${crumb.path === data.path ? 'ring-1 ring-border font-medium text-foreground' : 'text-muted-foreground'}`}
                  onClick={() => void load(crumb.path)}
                >
                  {crumb.label}
                </Button>
              </div>
            ))}
          </nav>

          <div className="flex items-center gap-2 shrink-0">
            <Badge variant="outline" className="font-mono text-xs tabular-nums">
              {dirs.length} 目录 · {files.length} 文件
            </Badge>
            {data.parent_path && (
              <Button type="button" size="xs" variant="outline" onClick={() => void load(data.parent_path)}>
                <ArrowUp className="size-3.5" />
                上级
              </Button>
            )}
            <Button type="button" size="xs" variant="outline" disabled={loading} onClick={() => void load(data.path, true)}>
              <RefreshCw className={`size-3.5 ${loading ? 'animate-spin' : ''}`} />
              刷新
            </Button>
          </div>
        </div>

        <div className="grid lg:grid-cols-[188px_minmax(0,1fr)]">
          <aside className="border-b bg-muted/15 p-3 lg:border-r lg:border-b-0" aria-label="子目录">
            <div className="mb-2 flex items-center justify-between px-1 text-xs font-medium text-muted-foreground">
              <span>子目录</span>
              <span className="font-mono tabular-nums">{dirs.length}</span>
            </div>
            {dirs.length > 0 ? (
              <div className="grid grid-cols-2 gap-1 sm:grid-cols-3 lg:grid-cols-1">
                {dirs.map(dir => (
                  <button
                    key={dir}
                    type="button"
                    onClick={() => void load(data.path + dir)}
                    className="flex items-center gap-2 rounded-md px-2.5 py-2 text-left text-sm transition-colors hover:bg-muted cursor-pointer"
                  >
                    <Folder className="size-4 shrink-0 text-muted-foreground" />
                    <span className="truncate font-mono text-xs" title={dir}>{dir.replace(/\/$/, '')}</span>
                  </button>
                ))}
              </div>
            ) : (
              <p className="rounded-md border border-dashed py-6 text-center text-xs text-muted-foreground">
                无子目录
              </p>
            )}
          </aside>

          <div className="min-w-0 space-y-3 p-4">
            <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
              <p className="font-mono text-xs text-muted-foreground">
                显示 {filteredFiles.length} / {files.length} 个文件
              </p>
              <div className="relative flex-1 sm:max-w-64">
                <Search className="pointer-events-none absolute top-1/2 left-3 size-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  type="search"
                  value={queryInput}
                  onChange={e => setQueryInput(e.target.value)}
                  placeholder="过滤当前目录..."
                  className="h-8 pl-8 pr-7 text-xs"
                />
                {queryInput && (
                  <button
                    type="button"
                    aria-label="清空过滤"
                    onClick={() => setQueryInput('')}
                    className="absolute top-1/2 right-1.5 grid size-5 -translate-y-1/2 place-items-center rounded text-muted-foreground hover:bg-muted hover:text-foreground cursor-pointer"
                  >
                    <X className="size-3" />
                  </button>
                )}
              </div>
            </div>

            {filteredFiles.length > 0 ? (
              <div className="rounded-lg border">
                <Table className="table-fixed">
                  <TableHeader>
                    <TableRow>
                      <TableHead className="w-9">
                        <Checkbox checked={allSelected} aria-label="全选当前文件" onCheckedChange={toggleAll} />
                      </TableHead>
                      <TableHead className="w-14">预览</TableHead>
                      <TableHead>文件信息</TableHead>
                      <TableHead className="hidden w-32 md:table-cell">大小 / 时间</TableHead>
                      <TableHead className="w-40 text-right sm:w-44">操作</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {filteredFiles.map(file => {
                      const name = displayName(file)
                      const isSelected = selected.has(file.url)
                      return (
                        <TableRow key={file.url} data-state={isSelected ? 'selected' : undefined}>
                          <TableCell>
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
                          </TableCell>
                          <TableCell>
                            <button
                              type="button"
                              onClick={() => setSelectedImage(file)}
                              className="checker-well block size-10 overflow-hidden rounded-md border transition-transform duration-150 hover:scale-105 cursor-pointer"
                              title={`预览 ${name}`}
                            >
                              <FadeImage
                                src={file.thumb_url}
                                alt={name}
                                className="h-full w-full object-cover"
                              />
                            </button>
                          </TableCell>
                          <TableCell className="min-w-0">
                            <button
                              type="button"
                              onClick={() => setSelectedImage(file)}
                              title={name}
                              className="block max-w-full truncate text-left font-medium text-foreground underline-offset-4 hover:underline cursor-pointer"
                            >
                              {name}
                            </button>
                            {file.original_name && (
                              <p className="truncate font-mono text-[11px] text-muted-foreground" title={file.name}>
                                {file.name}
                              </p>
                            )}
                            <div className="mt-0.5 flex items-center gap-1.5 min-w-0">
                              <Badge variant="secondary" className="shrink-0 font-mono text-[10px] py-0">
                                {fileExt(file)}
                              </Badge>
                              <span className="truncate font-mono text-[11px] text-muted-foreground/80" title={file.path}>
                                {file.path}
                              </span>
                              <span className="shrink-0 font-mono text-[11px] text-muted-foreground md:hidden">
                                · {file.size_human || '-'}
                              </span>
                            </div>
                          </TableCell>
                          <TableCell className="hidden whitespace-nowrap font-mono tabular-nums md:table-cell">
                            <p className="text-xs">{file.size_human || '-'}</p>
                            <p className="text-[11px] text-muted-foreground">{file.modified_at || '-'}</p>
                          </TableCell>
                          <TableCell className="text-right whitespace-nowrap">
                            <div className="inline-flex items-center justify-end gap-0.5">
                              <Button
                                type="button"
                                size="xs"
                                variant="ghost"
                                className="px-1.5"
                                onClick={() => void copy(file.url, `url-${file.url}`)}
                              >
                                {copiedKey === `url-${file.url}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                                {copiedKey === `url-${file.url}` ? '已复制' : '复制'}
                              </Button>
                              {file.webp_url && (
                                <Button
                                  type="button"
                                  size="xs"
                                  variant="ghost"
                                  className="px-1.5"
                                  onClick={() => void copy(file.webp_url!, `webp-${file.url}`, '已复制 WebP 链接')}
                                >
                                  {copiedKey === `webp-${file.url}` ? '已复制' : 'WebP'}
                                </Button>
                              )}
                              <Button size="icon-sm" variant="ghost" className="hidden size-7 sm:inline-flex" asChild title="查看">
                                <a href={file.url} target="_blank" rel="noopener noreferrer" aria-label={`新窗口打开 ${name}`}>
                                  <ExternalLink className="size-3.5" />
                                </a>
                              </Button>
                              <Button
                                type="button"
                                size="icon-sm"
                                variant="destructive-ghost"
                                className="size-7"
                                disabled={deleting}
                                aria-label={`删除 ${name}`}
                                title="删除"
                                onClick={() => void removeOne(file)}
                              >
                                <Trash2 className="size-3.5" />
                              </Button>
                            </div>
                          </TableCell>
                        </TableRow>
                      )
                    })}
                  </TableBody>
                </Table>
              </div>
            ) : (
              <div className="flex flex-col items-center justify-center gap-1.5 rounded-lg border border-dashed py-14 text-center">
                <Inbox className="size-7 text-muted-foreground/50" />
                <p className="text-sm font-medium">{files.length ? '没有匹配的文件' : '当前目录没有文件'}</p>
                <p className="text-xs text-muted-foreground">
                  {files.length ? '换个关键词继续过滤当前目录。' : '可从左侧目录树进入其他目录浏览。'}
                </p>
              </div>
            )}
          </div>
        </div>
      </Card>

      {filteredFiles.length > 0 && selectedFiles.length > 0 && (
        <div className="sticky bottom-4 z-30 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-foreground/25 bg-card/95 px-4 py-3 text-xs shadow-lg backdrop-blur-md">
          <span className="font-medium tabular-nums">
            已选 {selectedFiles.length} 个文件 · {formatSize(selectedSize)}
          </span>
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
                  {filteredFiles.length > 1 && previewIndex >= 0 && (
                    <Badge variant="outline" className="shrink-0 font-mono text-[10px] font-normal tabular-nums">
                      {previewIndex + 1} / {filteredFiles.length}
                    </Badge>
                  )}
                </DialogTitle>
                <DialogDescription className="truncate font-mono text-xs">
                  {selectedImage.path}
                  {selectedImage.size_human ? ` · ${selectedImage.size_human}` : ''}
                  {selectedImage.modified_at ? ` · ${selectedImage.modified_at}` : ''}
                </DialogDescription>
              </DialogHeader>
              <div className="checker-well relative flex max-h-[72vh] min-h-[240px] items-center justify-center overflow-hidden rounded-lg border p-2">
                {filteredFiles.length > 1 && (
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
                    <a href={`/app/down?dw=${encodeURIComponent(selectedImage.path)}`}>
                      <Download className="size-3.5" />
                      下载
                    </a>
                  </Button>
                  <Button variant="outline" size="sm" asChild>
                    <a href={selectedImage.url} target="_blank" rel="noopener noreferrer">
                      <ExternalLink className="size-3.5" />
                      打开原图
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
