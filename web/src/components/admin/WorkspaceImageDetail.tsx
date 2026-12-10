import { useEffect, useRef, useState } from 'react'
import { AlertCircle, Check, ChevronLeft, ChevronRight, Copy, ExternalLink, Info, Loader2, Sparkles, Trash2, X } from 'lucide-react'
import type { NoticeType } from '@/shared/notify'
import { adminApi } from '@/shared/adminApi'
import { formatSize } from '@/shared/format'
import { invalidateCached } from '@/shared/swrCache'
import { useCopyFeedback } from '@/shared/useCopyFeedback'
import { useDelayedLoading } from '@/shared/useDelayedLoading'
import type { WorkspaceAsset, WorkspaceFolder, WorkspaceTransform } from '@/shared/workspaceApi'
import { workspaceApi } from '@/shared/workspaceApi'
import { useConfirmDialog } from '@/components/ConfirmDialog'
import { FadeImage } from '@/components/FadeImage'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Separator } from '@/components/ui/separator'
import { Skeleton } from '@/components/ui/skeleton'

const ROOT_SENTINEL = '__root__'

interface TransformPreset {
  label: string
  sizeMode: 'pixels' | 'scale' | 'original'
  width?: string
  height?: string
  scale?: string
  fit?: NonNullable<WorkspaceTransform['fit']>
  format?: WorkspaceTransform['format']
  quality?: string
}

const TRANSFORM_PRESETS: TransformPreset[] = [
  { label: '800px 宽', sizeMode: 'pixels', width: '800', height: '', fit: 'scale-down' },
  { label: '1200px 宽', sizeMode: 'pixels', width: '1200', height: '', fit: 'scale-down' },
  { label: '50% 缩放', sizeMode: 'scale', scale: '0.5' },
  { label: '原尺寸转 WebP', sizeMode: 'original', format: 'webp', quality: '85' }
]

function formatCreatedAt(raw?: string): string {
  if (!raw) return ''
  const date = new Date(raw)
  if (Number.isNaN(date.getTime()) || date.getFullYear() <= 1970) return ''
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`
}

interface WorkspaceImageDetailProps {
  id: string
  highlightVariantId?: string
  folders: WorkspaceFolder[]
  embedded?: boolean
  isAdmin?: boolean
  positionLabel?: string
  onPrev?: () => void
  onNext?: () => void
  onNotice: (message: string, type?: NoticeType) => void
  onClose?: () => void
  onRemoved: () => void
  onChanged: () => void
}

export default function WorkspaceImageDetail({
  id,
  highlightVariantId,
  folders,
  embedded = false,
  isAdmin = false,
  positionLabel,
  onPrev,
  onNext,
  onNotice,
  onClose,
  onRemoved,
  onChanged
}: WorkspaceImageDetailProps) {
  const { copiedKey, copy } = useCopyFeedback(onNotice)
  const { confirm, dialog: confirmDialog } = useConfirmDialog()
  const formRef = useRef<HTMLFormElement>(null)

  const [image, setImage] = useState<WorkspaceAsset | undefined>()
  const [variants, setVariants] = useState<WorkspaceAsset[]>([])
  const [destination, setDestination] = useState('')
  const [sizeMode, setSizeMode] = useState<'pixels' | 'scale' | 'original'>('pixels')
  const [width, setWidth] = useState('800')
  const [height, setHeight] = useState('')
  const [scale, setScale] = useState('0.5')
  const [format, setFormat] = useState<WorkspaceTransform['format']>('png')
  const [fit, setFit] = useState<NonNullable<WorkspaceTransform['fit']>>('scale-down')
  const [quality, setQuality] = useState('85')
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const showInitialSkeleton = useDelayedLoading(loading && !image)

  useEffect(() => {
    let cancelled = false
    async function load() {
      setLoading(true)
      setError('')
      try {
        const data = await workspaceApi.image(id)
        if (cancelled) return
        setImage(data.image)
        setVariants(data.variants)
        setDestination(data.image.folder)
        if (data.image.content_type === 'image/png') setFormat('png')
        else if (data.image.content_type === 'image/webp') setFormat('webp')
        else setFormat('jpeg')
      } catch (err) {
        if (!cancelled) {
          setImage(undefined)
          setVariants([])
          setError(err instanceof Error ? err.message : '无法加载图片')
        }
      } finally {
        if (!cancelled) setLoading(false)
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [id])

  function applyPreset(preset: TransformPreset) {
    setSizeMode(preset.sizeMode)
    if (preset.width !== undefined) setWidth(preset.width)
    if (preset.height !== undefined) setHeight(preset.height)
    if (preset.scale !== undefined) setScale(preset.scale)
    if (preset.fit !== undefined) setFit(preset.fit)
    if (preset.format !== undefined) setFormat(preset.format)
    if (preset.quality !== undefined) setQuality(preset.quality)
    setError('')
  }

  function buildTransformOptions(): WorkspaceTransform | undefined {
    if (!formRef.current?.reportValidity()) return undefined
    setError('')
    const options: WorkspaceTransform = { format }
    if (format !== 'png') options.quality = Number(quality) || 85
    if (sizeMode === 'scale') options.scale = Number(scale)
    if (sizeMode === 'pixels') {
      const w = width ? Number(width) : 0
      const h = height ? Number(height) : 0
      if ((!w && !h) || (fit === 'cover' && (!w || !h))) {
        setError(fit === 'cover' ? '居中裁剪需要同时填写宽度和高度' : '请至少填写宽度或高度')
        return undefined
      }
      if (w) options.width = w
      if (h) options.height = h
      options.fit = fit
    }
    return options
  }

  const isCurrentImageLoaded = Boolean(image && image.id === id && !loading)
  const actionsDisabled = busy || !isCurrentImageLoaded

  function copyDynamicLink() {
    if (!isCurrentImageLoaded || !image) return
    const options = buildTransformOptions()
    if (!options) return
    const url = new URL(image.url, window.location.href)
    for (const [key, value] of Object.entries(options)) url.searchParams.set(key, String(value))
    void copy(url.toString(), 'dynamic-link', '已复制动态转换链接')
  }

  async function saveVariant(event: React.FormEvent) {
    event.preventDefault()
    if (!isCurrentImageLoaded || !image || busy) return
    const targetId = image.id
    const options = buildTransformOptions()
    if (!options) return
    setBusy(true)
    try {
      const item = await workspaceApi.createVariant(targetId, destination, options)
      setVariants(prev => [item, ...prev])
      onNotice('已预生成版本', 'success')
      onChanged()
    } catch (err) {
      setError(err instanceof Error ? err.message : '转换失败')
    } finally {
      setBusy(false)
    }
  }

  async function remove(variant?: WorkspaceAsset) {
    if (!isCurrentImageLoaded || !image || busy) return
    const targetImage = image
    const isLegacyDelete = !variant && Boolean(targetImage.legacy)
    if (isLegacyDelete && !(isAdmin && targetImage.legacy_path)) return
    const ok = await confirm({
      title: variant ? '删除预生成版本？' : isLegacyDelete ? '删除旧图及关联副本？' : '删除原图及所有版本？',
      description: variant
        ? `确认删除版本「${variant.filename}」？此操作不可恢复。`
        : isLegacyDelete
          ? `确认永久删除旧图「${targetImage.filename}」？关联缩略图与 WebP 副本也将同步清理，此操作不可恢复。`
          : '删除原图会同时删除它的全部预生成版本，此操作不可恢复。',
      confirmLabel: '确认删除',
      destructive: true
    })
    if (!ok) return
    setBusy(true)
    setError('')
    try {
      if (variant) {
        await workspaceApi.deleteVariant(targetImage.id, variant.id)
        setVariants(prev => prev.filter(item => item.id !== variant.id))
        onChanged()
      } else if (isLegacyDelete && targetImage.legacy_path) {
        const result = await adminApi.deleteFile(targetImage.legacy_path)
        if (result.code !== 200) throw new Error(result.msg || '删除失败')
        invalidateCached('admin:filer:')
        invalidateCached('admin:history:')
        invalidateCached('admin:chart')
        invalidateCached('admin:overview')
        onRemoved()
      } else {
        await workspaceApi.deleteImage(targetImage.id)
        onRemoved()
      }
      onNotice('已删除', 'success')
    } catch (err) {
      setError(err instanceof Error ? err.message : '删除失败')
    } finally {
      setBusy(false)
    }
  }

  if (loading && !image) {
    if (!showInitialSkeleton) return <div className="min-h-64" aria-busy="true" />
    return <Skeleton className="h-80 rounded-xl" />
  }

  const writableFolders = folders.filter(folder => !folder.browse_only)

  const content = (
    <div className="relative">
      {confirmDialog}
      {loading && image && (
        <div className="loading-bar absolute inset-x-0 -top-2 z-10 rounded-full" aria-hidden="true" />
      )}

      {image && (
        <div className={`space-y-5 transition-opacity duration-150 ${loading ? 'opacity-70' : 'opacity-100'}`}>
          {highlightVariantId && !image.legacy && (
            <Alert variant="muted" className="py-2.5 text-xs">
              <Info className="size-3.5" />
              <AlertDescription className="text-xs">
                当前打开的是所选变体对应的原图详情，可在下方「预生成版本」列表中定位或删除该变体。
              </AlertDescription>
            </Alert>
          )}

          <div className={`flex flex-wrap items-start justify-between gap-3 ${embedded ? 'pr-8' : 'px-5'}`}>
            <div className="min-w-0 space-y-1">
              <div className="flex items-center gap-2">
                <h2 className="truncate text-base leading-snug font-semibold tracking-tight">{image.filename}</h2>
                {positionLabel && (
                  <Badge variant="outline" className="shrink-0 font-mono text-[10px] font-normal tabular-nums">
                    {positionLabel}
                  </Badge>
                )}
              </div>
              <p className="font-mono text-xs text-muted-foreground">
                {image.folder || '根目录'} · {formatSize(image.size_bytes)}
                {image.width && image.height ? ` · ${image.width} × ${image.height}` : ''}
                {formatCreatedAt(image.created_at) ? ` · ${formatCreatedAt(image.created_at)}` : ''}
              </p>
            </div>
            <div className="flex flex-wrap items-center gap-1.5">
              <Button type="button" size="xs" onClick={() => void copy(image.url, 'url')}>
                {copiedKey === 'url' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                {copiedKey === 'url' ? '已复制' : '复制链接'}
              </Button>
              <Button
                type="button"
                variant="outline"
                size="xs"
                onClick={() => void copy(`![${image.filename}](${image.url})`, 'md', '已复制 Markdown')}
              >
                {copiedKey === 'md' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                {copiedKey === 'md' ? '已复制' : 'Markdown'}
              </Button>
              {image.webp_url && image.webp_url !== image.url && (
                <Button
                  type="button"
                  variant="outline"
                  size="xs"
                  onClick={() => void copy(new URL(image.webp_url!, window.location.href).href, 'webp', '已复制 WebP 链接')}
                >
                  {copiedKey === 'webp' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                  {copiedKey === 'webp' ? '已复制' : 'WebP'}
                </Button>
              )}
              <Button variant="outline" size="xs" asChild>
                <a href={image.url} target="_blank" rel="noopener noreferrer">
                  <ExternalLink className="size-3.5" />
                  原图
                </a>
              </Button>
              {(!image.legacy || (isAdmin && image.legacy_path)) && (
                <Button
                  type="button"
                  variant="destructive-ghost"
                  size="xs"
                  disabled={actionsDisabled}
                  onClick={() => void remove()}
                >
                  <Trash2 className="size-3.5" />
                  {image.legacy ? '删除旧图' : '删除原图'}
                </Button>
              )}
              {onClose && !embedded && (
                <Button type="button" variant="ghost" size="icon-xs" aria-label="关闭图片详情" onClick={onClose}>
                  <X className="size-3.5" />
                </Button>
              )}
            </div>
          </div>

          <div className={`space-y-5 ${embedded ? '' : 'px-5'}`}>
            <div className={image.legacy ? '' : 'grid gap-5 md:grid-cols-2'}>
              <div className="checker-well relative flex min-h-56 items-center justify-center overflow-hidden rounded-lg border p-3">
                {onPrev && (
                  <Button
                    type="button"
                    size="icon-sm"
                    variant="secondary"
                    aria-label="上一张"
                    title="上一张 (←)"
                    onClick={onPrev}
                    className="absolute left-2.5 top-1/2 z-10 -translate-y-1/2 rounded-full border bg-background/85 shadow-sm backdrop-blur-xs hover:bg-background"
                  >
                    <ChevronLeft className="size-4" />
                  </Button>
                )}
                {onNext && (
                  <Button
                    type="button"
                    size="icon-sm"
                    variant="secondary"
                    aria-label="下一张"
                    title="下一张 (→)"
                    onClick={onNext}
                    className="absolute right-2.5 top-1/2 z-10 -translate-y-1/2 rounded-full border bg-background/85 shadow-sm backdrop-blur-xs hover:bg-background"
                  >
                    <ChevronRight className="size-4" />
                  </Button>
                )}
                <a
                  href={image.url}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="flex max-w-full items-center justify-center"
                >
                  <FadeImage
                    key={image.id}
                    src={image.url}
                    alt={image.filename}
                    loading="eager"
                    className="max-h-72 max-w-full rounded object-contain"
                  />
                </a>
              </div>

              {!image.legacy && (
                <form ref={formRef} onSubmit={saveVariant} className="space-y-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <p className="text-sm font-medium">实时转换与预生成</p>
                    <div className="flex flex-wrap items-center gap-1">
                      {TRANSFORM_PRESETS.map(preset => (
                        <button
                          key={preset.label}
                          type="button"
                          disabled={busy}
                          onClick={() => applyPreset(preset)}
                          className="rounded-md border bg-muted/40 px-2 py-0.5 text-[11px] text-muted-foreground transition-colors hover:border-foreground/30 hover:bg-muted hover:text-foreground disabled:opacity-50 cursor-pointer"
                        >
                          {preset.label}
                        </button>
                      ))}
                    </div>
                  </div>

                  <div className="grid grid-cols-2 gap-3">
                    <div className="space-y-1.5">
                      <Label className="text-xs">输出格式</Label>
                      <Select value={format} onValueChange={v => setFormat(v as WorkspaceTransform['format'])} disabled={busy}>
                        <SelectTrigger size="sm">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="png">PNG</SelectItem>
                          <SelectItem value="jpeg">JPEG</SelectItem>
                          <SelectItem value="webp">WebP</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>

                    <div className="space-y-1.5">
                      <Label className="text-xs">尺寸模式</Label>
                      <Select value={sizeMode} onValueChange={v => setSizeMode(v as 'pixels' | 'scale' | 'original')} disabled={busy}>
                        <SelectTrigger size="sm">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="pixels">指定像素</SelectItem>
                          <SelectItem value="scale">按比例缩放</SelectItem>
                          <SelectItem value="original">保持原尺寸</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                  </div>

                  {sizeMode === 'pixels' && (
                    <>
                      <div className="grid grid-cols-2 gap-3">
                        <div className="space-y-1.5">
                          <Label className="text-xs">宽度（px）</Label>
                          <Input
                            type="number"
                            min={1}
                            max={4096}
                            value={width}
                            onChange={e => setWidth(e.target.value)}
                            placeholder="自动"
                            disabled={busy}
                            className="h-8"
                          />
                        </div>
                        <div className="space-y-1.5">
                          <Label className="text-xs">高度（px）</Label>
                          <Input
                            type="number"
                            min={1}
                            max={4096}
                            value={height}
                            onChange={e => setHeight(e.target.value)}
                            placeholder="自动"
                            disabled={busy}
                            className="h-8"
                          />
                        </div>
                      </div>
                      <div className="space-y-1.5">
                        <Label className="text-xs">适配方式</Label>
                        <Select value={fit} onValueChange={v => setFit(v as NonNullable<WorkspaceTransform['fit']>)} disabled={busy}>
                          <SelectTrigger size="sm">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            <SelectItem value="scale-down">按比例缩小</SelectItem>
                            <SelectItem value="contain">按比例缩放</SelectItem>
                            <SelectItem value="cover">居中裁剪填满</SelectItem>
                          </SelectContent>
                        </Select>
                      </div>
                    </>
                  )}

                  {sizeMode === 'scale' && (
                    <div className="space-y-1.5">
                      <Label className="text-xs">缩放倍数（0.01–4）</Label>
                      <Input
                        type="number"
                        min={0.01}
                        max={4}
                        step="any"
                        required
                        value={scale}
                        onChange={e => setScale(e.target.value)}
                        disabled={busy}
                        className="h-8"
                      />
                    </div>
                  )}

                  {format !== 'png' && (
                    <div className="space-y-1.5">
                      <Label className="text-xs">画质（1–100）</Label>
                      <Input
                        type="number"
                        min={1}
                        max={100}
                        required
                        value={quality}
                        onChange={e => setQuality(e.target.value)}
                        disabled={busy}
                        className="h-8"
                      />
                    </div>
                  )}

                  {writableFolders.length > 0 && (
                    <div className="space-y-1.5">
                      <Label className="text-xs">保存目录</Label>
                      <Select
                        value={destination || ROOT_SENTINEL}
                        onValueChange={v => setDestination(v === ROOT_SENTINEL ? '' : v)}
                        disabled={busy}
                      >
                        <SelectTrigger size="sm">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value={ROOT_SENTINEL}>根目录</SelectItem>
                          {writableFolders.map(folder => (
                            <SelectItem key={folder.path} value={folder.path}>{folder.path}</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  )}

                  <div className="flex flex-wrap gap-2 pt-1">
                    <Button type="button" variant="outline" size="sm" disabled={actionsDisabled} onClick={copyDynamicLink}>
                      {copiedKey === 'dynamic-link' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                      {copiedKey === 'dynamic-link' ? '已复制链接' : '复制动态链接'}
                    </Button>
                    <Button type="submit" size="sm" disabled={actionsDisabled}>
                      {busy ? <Loader2 className="size-3.5 animate-spin" /> : <Sparkles className="size-3.5" />}
                      {busy ? '处理中...' : '预生成版本'}
                    </Button>
                  </div>
                </form>
              )}
            </div>

            {!image.legacy && <Separator />}

            {!image.legacy && (
              <div className="space-y-2.5">
                <p className="text-sm font-medium">预生成版本（{variants.length}）</p>
                {variants.length === 0 ? (
                  <p className="text-xs text-muted-foreground">暂无预生成版本</p>
                ) : (
                  <ul className="divide-y rounded-lg border">
                    {variants.map(item => {
                      const highlighted = highlightVariantId === item.id
                      return (
                        <li
                          key={item.id}
                          className={`flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm transition-colors ${
                            highlighted ? 'bg-muted/60' : ''
                          }`}
                        >
                          <div className="min-w-0">
                            <div className="flex items-center gap-1.5">
                              <a
                                href={item.url}
                                target="_blank"
                                rel="noopener noreferrer"
                                className="block truncate font-medium underline-offset-4 hover:underline"
                              >
                                {item.filename}
                              </a>
                              {highlighted && (
                                <Badge variant="secondary" className="shrink-0 text-[10px] py-0">
                                  已选变体
                                </Badge>
                              )}
                            </div>
                            <p className="font-mono text-xs text-muted-foreground">
                              {item.folder || '根目录'} · {formatSize(item.size_bytes)}
                            </p>
                          </div>
                          <div className="flex items-center gap-1">
                            <Button
                              type="button"
                              size="xs"
                              variant="outline"
                              onClick={() => void copy(item.url, `variant-${item.id}`)}
                            >
                              {copiedKey === `variant-${item.id}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                              {copiedKey === `variant-${item.id}` ? '已复制' : '复制'}
                            </Button>
                            <Button
                              type="button"
                              size="xs"
                              variant="destructive-ghost"
                              disabled={actionsDisabled}
                              onClick={() => void remove(item)}
                            >
                              <Trash2 className="size-3" />
                              删除
                            </Button>
                          </div>
                        </li>
                      )
                    })}
                  </ul>
                )}
              </div>
            )}
          </div>
        </div>
      )}

      {error && (
        <div className={embedded ? 'pt-3' : 'px-5 pt-2'}>
          <Alert variant="destructive">
            <AlertCircle className="size-4" />
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        </div>
      )}
    </div>
  )

  if (embedded) {
    return <div id="workspace-image-detail" tabIndex={-1} aria-label="图片详情">{content}</div>
  }

  return (
    <Card id="workspace-image-detail" tabIndex={-1} aria-label="图片详情">
      {content}
    </Card>
  )
}
