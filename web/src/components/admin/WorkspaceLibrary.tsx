import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  AlertCircle,
  Check,
  ChevronRight,
  Copy,
  ExternalLink,
  Folder,
  FolderOpen,
  FolderPlus,
  ImagePlus,
  KeyRound,
  LayoutGrid,
  List,
  Loader2,
  Search,
  Trash2,
  Upload,
  X
} from 'lucide-react'
import type { NoticeType } from '@/shared/notify'
import { adminApi } from '@/shared/adminApi'
import {
  expandWorkspaceBatchDeleteOutcome,
  planWorkspaceBatchDelete,
  runBatchDelete,
  summarizeBatchDelete
} from '@/shared/batchDelete'
import { extractImageFiles, isTextEntryTarget } from '@/shared/clipboardFiles'
import { formatSize } from '@/shared/format'
import { applySelectionToggle } from '@/shared/selection'
import { fetchCached, getCached, invalidateCached, prefetchCached } from '@/shared/swrCache'
import { useCopyFeedback } from '@/shared/useCopyFeedback'
import { useDelayedLoading } from '@/shared/useDelayedLoading'
import type { WorkspaceAsset, WorkspaceFolder, WorkspaceUser } from '@/shared/workspaceApi'
import { workspaceApi } from '@/shared/workspaceApi'
import { useConfirmDialog } from '@/components/ConfirmDialog'
import { FadeImage } from '@/components/FadeImage'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Progress } from '@/components/ui/progress'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import AdminFiler from '@/components/admin/AdminFiler'
import WorkspaceAdmin from '@/components/admin/WorkspaceAdmin'
import WorkspaceImageDetail from '@/components/admin/WorkspaceImageDetail'

const ROOT_SENTINEL = '__root__'
const VIEW_MODE_KEY = 'easyimage-workspace-view'
const MAX_TRANSFORM_PIXELS = 20_000_000
const MAX_TRANSFORM_BYTES = 32 * 1024 * 1024

interface WorkspaceLibraryProps {
  isAdmin: boolean
  maxUploadSize: number
  onNotice: (message: string, type?: NoticeType) => void
}

interface FolderTreeNode {
  name: string
  path: string
  browseOnly: boolean
  children: FolderTreeNode[]
}

function buildFolderTree(folders: WorkspaceFolder[]): FolderTreeNode[] {
  const byPath = new Map<string, FolderTreeNode>()
  const roots: FolderTreeNode[] = []

  const ensureNode = (fullPath: string, browseOnly: boolean): FolderTreeNode => {
    const existing = byPath.get(fullPath)
    if (existing) {
      if (!browseOnly) existing.browseOnly = false
      return existing
    }
    const idx = fullPath.lastIndexOf('/')
    const name = idx >= 0 ? fullPath.slice(idx + 1) : fullPath
    const node: FolderTreeNode = { name, path: fullPath, browseOnly, children: [] }
    byPath.set(fullPath, node)
    if (idx >= 0) {
      const parent = ensureNode(fullPath.slice(0, idx), browseOnly)
      parent.children.push(node)
    } else {
      roots.push(node)
    }
    return node
  }

  for (const folder of folders) {
    ensureNode(folder.path, Boolean(folder.browse_only))
  }
  return roots
}

function workspaceThumbURL(image: WorkspaceAsset): string {
  if (!image.url || image.content_type === 'image/svg+xml' || image.size_bytes <= 16_384) {
    return image.url
  }
  if (!image.legacy) {
    if (
      image.size_bytes <= MAX_TRANSFORM_BYTES &&
      (!image.width || !image.height || image.width * image.height <= MAX_TRANSFORM_PIXELS)
    ) {
      return `${image.url}?width=240&height=240&fit=cover&format=jpeg&quality=75`
    }
    return image.url
  }
  try {
    const parsed = new URL(image.url, window.location.href)
    if (parsed.origin === window.location.origin) {
      const sourcePath = image.legacy_path || decodeURIComponent(parsed.pathname)
      return `/app/thumb?img=${encodeURIComponent(sourcePath)}`
    }
  } catch {
    // Fall back to direct URL if parsing/decoding fails.
  }
  return image.url
}

function readInitialSection(isAdmin: boolean): 'library' | 'files' | 'admin' {
  if (!isAdmin || typeof window === 'undefined') return 'library'
  const tab = new URLSearchParams(window.location.search).get('tab')
  if (tab === 'files' || tab === 'admin') return tab
  return 'library'
}

function canDeleteAsset(asset: WorkspaceAsset, isAdmin: boolean): boolean {
  return !asset.legacy || (isAdmin && Boolean(asset.legacy_path))
}

function imagesCacheKey(targetOwner: string, targetFolder: string | null) {
  return `ws:images:${targetOwner}:${targetFolder === null ? '__all__' : targetFolder}`
}

function readInitialViewMode(): 'list' | 'grid' {
  if (typeof window === 'undefined') return 'grid'
  try {
    const stored = window.localStorage.getItem(VIEW_MODE_KEY)
    if (stored === 'list' || stored === 'grid') return stored
  } catch {
    // Ignore storage restrictions.
  }
  return 'grid'
}

export default function WorkspaceLibrary({ isAdmin, maxUploadSize, onNotice }: WorkspaceLibraryProps) {
  const { copiedKey, copy } = useCopyFeedback(onNotice)
  const { confirm, dialog: confirmDialog } = useConfirmDialog()

  const cachedMe = getCached<WorkspaceUser>('ws:me')
  const initialOwner = cachedMe?.id || (isAdmin ? 'admin' : '')
  const cachedUsers = getCached<{ items: WorkspaceUser[] }>('ws:users')?.items
  const cachedFolders = initialOwner
    ? getCached<{ items: WorkspaceFolder[] }>(`ws:folders:${initialOwner}`)?.items
    : undefined
  const cachedImagesData = initialOwner
    ? getCached<{ items: WorkspaceAsset[]; next_cursor: string }>(imagesCacheKey(initialOwner, null))
    : undefined

  const [me, setMe] = useState<WorkspaceUser | undefined>(cachedMe)
  const [users, setUsers] = useState<WorkspaceUser[]>(cachedUsers ?? [])
  const [owner, setOwner] = useState(initialOwner)
  const [section, setSection] = useState<'library' | 'files' | 'admin'>(() => readInitialSection(isAdmin))
  const [folderFilter, setFolderFilter] = useState<string | null>(null)
  const [folders, setFolders] = useState<WorkspaceFolder[]>(cachedFolders ?? [])
  const [expandedFolders, setExpandedFolders] = useState<Set<string>>(() => new Set())
  const [showNewFolder, setShowNewFolder] = useState(false)
  const [folderPath, setFolderPath] = useState('')
  const [uploadFolder, setUploadFolder] = useState('')
  const [uploadStatus, setUploadStatus] = useState('')
  const uploadInputRef = useRef<HTMLInputElement>(null)
  const [images, setImages] = useState<WorkspaceAsset[]>(cachedImagesData?.items ?? [])
  const [cursor, setCursor] = useState(cachedImagesData?.next_cursor ?? '')
  const [selected, setSelected] = useState('')
  const [selectedVariantId, setSelectedVariantId] = useState<string | undefined>()
  const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set())
  const lastSelectedIdRef = useRef<string | null>(null)
  const shiftHeldRef = useRef(false)
  const [searchQuery, setSearchQuery] = useState('')
  const [viewMode, setViewMode] = useState<'list' | 'grid'>(readInitialViewMode)
  const [loadingImages, setLoadingImages] = useState(!cachedImagesData)
  const [hasLoadedImages, setHasLoadedImages] = useState(Boolean(cachedImagesData))
  const [dragActive, setDragActive] = useState(false)
  const [action, setAction] = useState<'upload' | 'folder' | 'delete' | ''>('')
  const [showTokenDialog, setShowTokenDialog] = useState(false)
  const [token, setToken] = useState('')
  const [tokenBusy, setTokenBusy] = useState(false)
  const [accountError, setAccountError] = useState('')
  const [libraryError, setLibraryError] = useState('')
  const showInitialSkeleton = useDelayedLoading(!me, 180)

  const imageRequestRef = useRef(0)
  const accountRequestRef = useRef(0)
  const ownerRef = useRef(owner)
  ownerRef.current = owner
  const folderFilterRef = useRef(folderFilter)
  folderFilterRef.current = folderFilter
  const cursorRef = useRef(cursor)
  cursorRef.current = cursor

  const folderTree = useMemo(() => buildFolderTree(folders), [folders])

  const activeAccount = useMemo(
    () => (owner === me?.id ? me : users.find(user => user.id === owner)),
    [owner, me, users]
  )
  const hasLimit = Boolean(activeAccount?.quota_bytes)
  const usagePercent = useMemo(() => {
    if (!activeAccount?.quota_bytes) return 0
    return Math.min(100, Math.round((activeAccount.used_bytes / activeAccount.quota_bytes) * 100))
  }, [activeAccount])

  const filteredImages = useMemo(() => {
    const query = searchQuery.trim().toLowerCase()
    if (!query) return images
    return images.filter(item =>
      item.filename.toLowerCase().includes(query) ||
      item.folder.toLowerCase().includes(query)
    )
  }, [images, searchQuery])

  const filteredIds = useMemo(() => filteredImages.map(item => item.id), [filteredImages])
  const selectedAssets = useMemo(
    () => filteredImages.filter(item => selectedIds.has(item.id)),
    [filteredImages, selectedIds]
  )
  const selectedTotalSize = useMemo(
    () => selectedAssets.reduce((sum, item) => sum + (item.size_bytes || 0), 0),
    [selectedAssets]
  )
  const deletableSelected = useMemo(
    () => selectedAssets.filter(item => canDeleteAsset(item, isAdmin)),
    [selectedAssets, isAdmin]
  )
  const allFilteredSelected = filteredImages.length > 0 && selectedAssets.length === filteredImages.length
  const folderBreadcrumbs = useMemo(() => {
    if (!folderFilter) return []
    const parts = folderFilter.split('/').filter(Boolean)
    let acc = ''
    return parts.map(label => {
      acc = acc ? `${acc}/${label}` : label
      return { label, path: acc }
    })
  }, [folderFilter])

  const selectedOriginalImages = useMemo(() => {
    const seen = new Set<string>()
    const list: WorkspaceAsset[] = []
    for (const item of filteredImages) {
      const detailID = item.image_id || item.id
      if (seen.has(detailID)) continue
      seen.add(detailID)
      list.push(item)
    }
    return list
  }, [filteredImages])

  const selectedDetailIndex = useMemo(() => {
    if (!selected) return -1
    return selectedOriginalImages.findIndex(item => (item.image_id || item.id) === selected)
  }, [selected, selectedOriginalImages])

  const stepSelectedDetail = useCallback((delta: number) => {
    if (selectedOriginalImages.length <= 1 || selectedDetailIndex < 0) return
    const nextIdx = (selectedDetailIndex + delta + selectedOriginalImages.length) % selectedOriginalImages.length
    const next = selectedOriginalImages[nextIdx]
    setSelectedVariantId(undefined)
    setSelected(next.image_id || next.id)
  }, [selectedOriginalImages, selectedDetailIndex])

  useEffect(() => {
    if (!selected || selectedOriginalImages.length <= 1) return
    const onKeyDown = (event: KeyboardEvent) => {
      const target = event.target as HTMLElement | null
      if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable)) {
        return
      }
      if (event.key === 'ArrowLeft') {
        event.preventDefault()
        stepSelectedDetail(-1)
      } else if (event.key === 'ArrowRight') {
        event.preventDefault()
        stepSelectedDetail(1)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [selected, selectedOriginalImages.length, stepSelectedDetail])

  function changeSection(next: 'library' | 'files' | 'admin') {
    if (action) return
    setSection(next)
    if (!isAdmin || typeof window === 'undefined') return
    const url = new URL(window.location.href)
    if (next === 'library') url.searchParams.delete('tab')
    else url.searchParams.set('tab', next)
    if (next !== 'files') url.searchParams.delete('path')
    window.history.replaceState(window.history.state, '', `${url.pathname}${url.search}`)
  }

  function changeOwner(nextOwner: string) {
    if (nextOwner === owner || action) return
    const nextFolders = getCached<{ items: WorkspaceFolder[] }>(`ws:folders:${nextOwner}`)?.items
    const nextImages = getCached<{ items: WorkspaceAsset[]; next_cursor: string }>(imagesCacheKey(nextOwner, null))
    setFolderFilter(null)
    setUploadFolder('')
    setFolderPath('')
    setExpandedFolders(new Set())
    setSelected('')
    setSelectedVariantId(undefined)
    setSelectedIds(new Set())
    lastSelectedIdRef.current = null
    setSearchQuery('')
    setLibraryError('')
    setFolders(nextFolders ?? [])
    setImages(nextImages?.items ?? [])
    setCursor(nextImages?.next_cursor ?? '')
    setHasLoadedImages(Boolean(nextImages))
    setLoadingImages(!nextImages)
    setOwner(nextOwner)
  }

  function changeViewMode(next: 'list' | 'grid') {
    setViewMode(next)
    try {
      window.localStorage.setItem(VIEW_MODE_KEY, next)
    } catch {
      // Ignore storage restrictions.
    }
  }

  const loadAccounts = useCallback(async (force = false) => {
    const request = ++accountRequestRef.current
    try {
      const [account, tenants] = await Promise.all([
        force ? workspaceApi.me() : fetchCached('ws:me', () => workspaceApi.me(), 5_000),
        isAdmin
          ? (force ? workspaceApi.users() : fetchCached('ws:users', () => workspaceApi.users(), 5_000))
          : Promise.resolve({ items: [] as WorkspaceUser[] })
      ])
      if (request !== accountRequestRef.current) return
      setMe(account)
      setUsers(tenants.items)
      setOwner(prev => prev || account.id)
      setAccountError('')
    } catch (err) {
      if (request === accountRequestRef.current) {
        setAccountError(err instanceof Error ? err.message : '无法加载图片库')
      }
    }
  }, [isAdmin])

  const loadFolders = useCallback(async (targetOwner: string, force = false) => {
    if (!targetOwner) return
    const key = `ws:folders:${targetOwner}`
    const cached = getCached<{ items: WorkspaceFolder[] }>(key)
    if (cached) setFolders(cached.items)
    try {
      const data = force
        ? await workspaceApi.folders(targetOwner)
        : await fetchCached(key, () => workspaceApi.folders(targetOwner), 5_000)
      if (ownerRef.current === targetOwner) setFolders(data.items)
    } catch (err) {
      if (ownerRef.current === targetOwner) {
        onNotice(err instanceof Error ? err.message : '无法加载目录', 'danger')
      }
    }
  }, [onNotice])

  const loadImages = useCallback(async (targetOwner: string, targetFolder: string | null, more = false, force = false) => {
    if (!targetOwner) return
    if (targetOwner !== ownerRef.current || targetFolder !== folderFilterRef.current) return
    const request = ++imageRequestRef.current
    const reqCursor = more ? cursorRef.current : ''
    const key = imagesCacheKey(targetOwner, targetFolder)
    if (!more) {
      setCursor('')
      const cached = !force ? getCached<{ items: WorkspaceAsset[]; next_cursor: string }>(key) : undefined
      if (cached) {
        setImages(cached.items)
        setCursor(cached.next_cursor)
        setHasLoadedImages(true)
      }
    }
    setLoadingImages(true)
    setLibraryError('')
    try {
      const data = more || force
        ? await workspaceApi.images(targetOwner, targetFolder, reqCursor)
        : await fetchCached(key, () => workspaceApi.images(targetOwner, targetFolder, ''), 5_000)
      if (request !== imageRequestRef.current || ownerRef.current !== targetOwner || folderFilterRef.current !== targetFolder) return
      setImages(prev => (more ? [...prev, ...data.items] : data.items))
      setCursor(data.next_cursor)
      setHasLoadedImages(true)
    } catch (err) {
      if (request === imageRequestRef.current && ownerRef.current === targetOwner && folderFilterRef.current === targetFolder) {
        if (!more) {
          setImages([])
          setCursor('')
          setHasLoadedImages(true)
        }
        setLibraryError(err instanceof Error ? err.message : '无法加载图片')
      }
    } finally {
      if (request === imageRequestRef.current) setLoadingImages(false)
    }
  }, [])

  useEffect(() => {
    void loadAccounts()
  }, [loadAccounts])

  useEffect(() => {
    if (!owner) return
    void loadFolders(owner)
  }, [owner, loadFolders])

  useEffect(() => {
    if (!owner) return
    setSelected('')
    setSelectedIds(new Set())
    void loadImages(owner, folderFilter, false)
  }, [owner, folderFilter, loadImages])

  function selectFolder(path: string | null) {
    setFolderFilter(path)
    setUploadFolder(path && !folders.some(folder => folder.path === path && folder.browse_only) ? path : '')
    if (path) {
      setExpandedFolders(prev => {
        const next = new Set(prev)
        const parts = path.split('/')
        let acc = ''
        for (const part of parts) {
          acc = acc ? `${acc}/${part}` : part
          next.add(acc)
        }
        return next
      })
    }
  }

  function toggleFolderExpand(path: string) {
    setExpandedFolders(prev => {
      const next = new Set(prev)
      if (next.has(path)) next.delete(path)
      else next.add(path)
      return next
    })
  }

  function selectImage(asset: WorkspaceAsset) {
    const originalID = asset.image_id || asset.id
    setSelectedVariantId(asset.image_id ? asset.id : undefined)
    setSelected(originalID)
  }

  function toggleSelectedId(id: string, shiftKey = false) {
    setSelectedIds(prev => applySelectionToggle(prev, filteredIds, id, lastSelectedIdRef.current, shiftKey))
    lastSelectedIdRef.current = id
  }

  function toggleAllFiltered() {
    lastSelectedIdRef.current = null
    setSelectedIds(allFilteredSelected ? new Set() : new Set(filteredIds))
  }

  function openNewFolderForm() {
    if (showNewFolder) {
      setShowNewFolder(false)
      setFolderPath('')
      return
    }
    const canPrefill = Boolean(
      folderFilter && !folders.some(folder => folder.path === folderFilter && folder.browse_only)
    )
    setFolderPath(canPrefill ? `${folderFilter}/` : '')
    setShowNewFolder(true)
  }

  async function removeOne(item: WorkspaceAsset) {
    if (action || loadingImages || !canDeleteAsset(item, isAdmin)) return
    const ok = await confirm({
      title: item.legacy
        ? '永久删除旧图？'
        : item.image_id
          ? '删除预生成版本？'
          : '永久删除原图及所有版本？',
      description: item.legacy
        ? `确认永久删除「${item.filename}」？关联缩略图与 WebP 副本也将同步清理，此操作不可恢复。`
        : item.image_id
          ? `确认删除版本「${item.filename}」？此操作不可恢复。`
          : `确认删除原图「${item.filename}」？它的全部预生成版本也会一并删除，此操作不可恢复。`,
      confirmLabel: '确认删除',
      destructive: true
    })
    if (!ok) return

    setAction('delete')
    try {
      if (item.legacy) {
        const result = await adminApi.deleteFile(item.legacy_path!)
        if (result.code !== 200) throw new Error(result.msg || '删除失败')
        invalidateCached('admin:filer:')
        invalidateCached('admin:history:')
        invalidateCached('admin:chart')
        invalidateCached('admin:overview')
      } else if (item.image_id) {
        await workspaceApi.deleteVariant(item.image_id, item.id)
      } else {
        await workspaceApi.deleteImage(item.id)
      }

      const removedIds = new Set([item.id])
      if (!item.legacy && !item.image_id) {
        for (const candidate of images) {
          if (!candidate.legacy && candidate.image_id === item.id) removedIds.add(candidate.id)
        }
      }
      invalidateCached(`ws:images:${owner}:`)
      invalidateCached(`ws:folders:${owner}`)
      invalidateCached('ws:me')
      setImages(prev => prev.filter(asset => !removedIds.has(asset.id)))
      setSelectedIds(prev => new Set([...prev].filter(id => !removedIds.has(id))))
      void Promise.all([loadImages(owner, folderFilter, false, true), loadAccounts(true)])
      onNotice('已删除', 'success')
    } catch (err) {
      onNotice(err instanceof Error ? err.message : '删除失败', 'danger')
    } finally {
      setAction('')
    }
  }

  async function removeSelected() {
    if (deletableSelected.length === 0 || action || loadingImages) return
    const totalSize = deletableSelected.reduce((sum, item) => sum + (item.size_bytes || 0), 0)
    const ok = await confirm({
      title: `批量删除 ${deletableSelected.length} 张图片？`,
      description: `总计 ${formatSize(totalSize)}，删除原图会同时清理关联版本与副本，此操作不可恢复。`,
      confirmLabel: '确认批量删除',
      destructive: true
    })
    if (!ok) return

    setAction('delete')
    try {
      const { directTargets, cascadedByOriginal } = planWorkspaceBatchDelete(deletableSelected)
      const byId = new Map(directTargets.map(item => [item.id, item]))
      const rawOutcome = await runBatchDelete(
        directTargets.map(item => item.id),
        async id => {
          const item = byId.get(id)!
          if (item.legacy) {
            if (!item.legacy_path) return { code: 400, msg: '缺少旧图路径' }
            return await adminApi.deleteFile(item.legacy_path)
          }
          if (item.image_id) {
            await workspaceApi.deleteVariant(item.image_id, item.id)
          } else {
            await workspaceApi.deleteImage(item.id)
          }
          return { code: 200, msg: '删除成功' }
        }
      )
      const outcome = expandWorkspaceBatchDeleteOutcome(rawOutcome, cascadedByOriginal)
      const deletedSet = new Set(outcome.succeeded)
      if (deletedSet.size > 0) {
        const deletedOriginals = new Set(
          directTargets
            .filter(item => !item.legacy && !item.image_id && deletedSet.has(item.id))
            .map(item => item.id)
        )
        const removedIds = new Set(deletedSet)
        for (const item of images) {
          if (!item.legacy && item.image_id && deletedOriginals.has(item.image_id)) {
            removedIds.add(item.id)
          }
        }
        invalidateCached(`ws:images:${owner}:`)
        invalidateCached(`ws:folders:${owner}`)
        invalidateCached('ws:me')
        if (directTargets.some(item => item.legacy && deletedSet.has(item.id))) {
          invalidateCached('admin:filer:')
          invalidateCached('admin:history:')
          invalidateCached('admin:chart')
          invalidateCached('admin:overview')
        }
        setImages(prev => prev.filter(item => !removedIds.has(item.id)))
        setSelectedIds(prev => new Set([...prev].filter(id => !removedIds.has(id))))
        void Promise.all([loadImages(owner, folderFilter, false, true), loadAccounts(true)])
      }
      const summary = summarizeBatchDelete(outcome)
      onNotice(summary.message, summary.type)
    } finally {
      setAction('')
    }
  }

  async function createFolder(event: React.FormEvent) {
    event.preventDefault()
    if (!folderPath.trim()) return
    setAction('folder')
    try {
      const folder = await workspaceApi.createFolder(owner, folderPath.trim())
      setFolderPath('')
      setShowNewFolder(false)
      invalidateCached(`ws:folders:${owner}`)
      await loadFolders(owner, true)
      selectFolder(folder.path)
      onNotice('已创建目录', 'success')
    } catch (err) {
      onNotice(err instanceof Error ? err.message : '目录创建失败', 'danger')
    } finally {
      setAction('')
    }
  }

  const uploadFiles = useCallback(async (files: File[]) => {
    if (!files.length || action) return
    const destination = uploadFolder
    setAction('upload')
    let completed = 0
    try {
      for (let i = 0; i < files.length; i++) {
        const file = files[i]
        setUploadStatus(`正在上传 (${i + 1}/${files.length})：${file.name}`)
        try {
          if (file.size > maxUploadSize) throw new Error(`单文件最大 ${formatSize(maxUploadSize)}`)
          await workspaceApi.upload(owner, destination, file)
          completed++
        } catch (err) {
          onNotice(`${file.name} · ${err instanceof Error ? err.message : '上传失败'}`, 'danger')
        }
      }
      if (completed > 0) {
        if (uploadInputRef.current) uploadInputRef.current.value = ''
        setSelected('')
        setSelectedVariantId(undefined)
        invalidateCached(`ws:images:${owner}:`)
        invalidateCached(`ws:folders:${owner}`)
        invalidateCached('ws:me')
        if (folderFilter !== null && folderFilter !== destination) {
          selectFolder(destination)
        } else {
          await loadImages(owner, folderFilter, false, true)
        }
        await loadAccounts(true)
        onNotice(`已上传 ${completed} 张原图`, 'success')
      }
    } finally {
      setUploadStatus('')
      setAction('')
    }
  }, [action, folderFilter, loadAccounts, loadImages, maxUploadSize, onNotice, owner, uploadFolder])

  useEffect(() => {
    if (section !== 'library' || selected || showTokenDialog || action) return
    const onPaste = (event: ClipboardEvent) => {
      if (isTextEntryTarget(event.target)) return
      const files = extractImageFiles(event.clipboardData?.items)
      if (files.length === 0) return
      event.preventDefault()
      void uploadFiles(files)
    }
    document.addEventListener('paste', onPaste)
    return () => document.removeEventListener('paste', onPaste)
  }, [section, selected, showTokenDialog, action, uploadFiles])

  async function changeToken(revoke: boolean) {
    if (me?.has_token) {
      const ok = await confirm({
        title: revoke ? '撤销当前 API 令牌？' : '重新生成 API 令牌？',
        description: revoke
          ? '撤销后使用该令牌的外部脚本将立即失去访问权限。'
          : '重新生成将使当前 API 令牌立即失效，且新令牌只显示一次。',
        confirmLabel: revoke ? '确认撤销' : '重新生成',
        destructive: revoke
      })
      if (!ok) return
    }
    setTokenBusy(true)
    try {
      if (revoke) {
        await workspaceApi.revokeToken()
        setToken('')
        onNotice('已撤销 API 令牌', 'success')
      } else {
        const res = await workspaceApi.rotateToken()
        setToken(res.token)
        onNotice('已生成新 API 令牌，请妥善保存', 'success')
      }
      invalidateCached('ws:me')
      await loadAccounts(true)
    } catch (err) {
      onNotice(err instanceof Error ? err.message : '令牌操作失败', 'danger')
    } finally {
      setTokenBusy(false)
    }
  }

  function renderTreeNodes(nodes: FolderTreeNode[], depth = 0): React.ReactNode {
    return nodes.map(node => {
      const hasChildren = node.children.length > 0
      const expanded = expandedFolders.has(node.path)
      const active = folderFilter === node.path
      return (
        <div key={node.path}>
          <div
            style={{ paddingLeft: `${depth * 14 + 4}px` }}
            className={`group relative flex items-center gap-1 rounded-md pr-2 py-1 text-xs transition-colors duration-150 ${
              active
                ? 'bg-secondary font-medium text-foreground ring-1 ring-border/80'
                : 'text-muted-foreground hover:bg-muted/70 hover:text-foreground'
            }`}
          >
            {hasChildren ? (
              <button
                type="button"
                aria-label={expanded ? `收起 ${node.name}` : `展开 ${node.name}`}
                onClick={e => {
                  e.stopPropagation()
                  toggleFolderExpand(node.path)
                }}
                className="grid size-6 shrink-0 place-items-center rounded text-muted-foreground hover:text-foreground cursor-pointer"
              >
                <ChevronRight
                  className={`size-3.5 transition-transform duration-150 ${expanded ? 'rotate-90' : ''}`}
                />
              </button>
            ) : (
              <span className="size-6 shrink-0" aria-hidden="true" />
            )}
            <button
              type="button"
              onClick={() => {
                if (active && hasChildren) toggleFolderExpand(node.path)
                else selectFolder(node.path)
              }}
              className="flex min-w-0 flex-1 items-center gap-1.5 py-1 text-left font-mono cursor-pointer"
            >
              {active || expanded ? (
                <FolderOpen className="size-3.5 shrink-0 text-foreground/80" />
              ) : (
                <Folder className="size-3.5 shrink-0 text-muted-foreground" />
              )}
              <span className="truncate" title={node.path}>{node.name}</span>
            </button>
          </div>
          {hasChildren && expanded && (
            <div className="mt-0.5 space-y-0.5">
              {renderTreeNodes(node.children, depth + 1)}
            </div>
          )}
        </div>
      )
    })
  }

  if (accountError) {
    return (
      <Alert variant="emphasis">
        <AlertCircle className="size-4" />
        <AlertDescription>{accountError}</AlertDescription>
      </Alert>
    )
  }

  if (!me) {
    if (!showInitialSkeleton) return <div className="min-h-[420px]" aria-busy="true" />
    return (
      <div className="space-y-4">
        <Skeleton className="h-16 rounded-xl" />
        <Skeleton className="h-96 rounded-xl" />
      </div>
    )
  }

  return (
    <div className="space-y-5">
      {confirmDialog}

      {isAdmin && (
        <Tabs value={section} onValueChange={v => changeSection(v as 'library' | 'files' | 'admin')}>
          <TabsList>
            <TabsTrigger value="library">图片与目录</TabsTrigger>
            <TabsTrigger
              value="files"
              onMouseEnter={() => prefetchCached('admin:filer:', () => adminApi.filer(new URLSearchParams()))}
              onFocus={() => prefetchCached('admin:filer:', () => adminApi.filer(new URLSearchParams()))}
            >
              本地文件
            </TabsTrigger>
            <TabsTrigger value="admin">租户与公开链接</TabsTrigger>
          </TabsList>
        </Tabs>
      )}

      {section === 'admin' ? (
        <WorkspaceAdmin
          users={users}
          onNotice={onNotice}
          onUsersChanged={() => {
            invalidateCached('ws:users')
            invalidateCached('ws:me')
            void loadAccounts(true)
          }}
          onLinksChanged={() => {
            setSelected('')
            invalidateCached(`ws:images:${owner}:`)
            void loadImages(owner, folderFilter, false, true)
          }}
        />
      ) : section === 'files' && isAdmin ? (
        <AdminFiler
          onNotice={onNotice}
          onFilesChanged={() => {
            invalidateCached('ws:images:admin:')
            invalidateCached('ws:folders:admin')
            if (owner === 'admin') {
              void Promise.all([loadFolders('admin', true), loadImages('admin', folderFilter, false, true)])
            }
          }}
        />
      ) : (
        <>
          {activeAccount && (
            <Card className="py-3.5">
              <CardContent className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                {isAdmin ? (
                  <div className="flex items-center gap-3">
                    <Label className="shrink-0 text-xs text-muted-foreground">查看账号</Label>
                    <Select value={owner} onValueChange={changeOwner} disabled={Boolean(action)}>
                      <SelectTrigger className="h-8 w-52 text-xs">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value={me.id}>{me.username}（管理员）</SelectItem>
                        {users.map(user => (
                          <SelectItem key={user.id} value={user.id}>
                            {user.username}{user.disabled ? '（停用）' : ''}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                ) : (
                  <div className="flex items-center gap-2">
                    <span className="font-semibold">{me.username}</span>
                    <Badge variant="secondary">成员</Badge>
                  </div>
                )}

                <div className="flex flex-wrap items-center gap-3 sm:justify-end">
                  <div className="flex flex-col gap-1.5 sm:min-w-48 sm:items-end">
                    <div className="flex items-center gap-2 text-xs">
                      <span className="text-muted-foreground">存储用量</span>
                      <span className="font-mono font-medium tabular-nums">
                        {formatSize(activeAccount.used_bytes)} / {hasLimit ? formatSize(activeAccount.quota_bytes) : '不限'}
                      </span>
                    </div>
                    {hasLimit && <Progress value={usagePercent} className="h-1.5 w-full sm:w-48" />}
                  </div>
                  <Button
                    type="button"
                    variant="outline"
                    size="xs"
                    onClick={() => setShowTokenDialog(true)}
                  >
                    <KeyRound className="size-3.5" />
                    API 令牌
                    {me.has_token && <span className="size-1.5 rounded-full bg-foreground" aria-hidden="true" />}
                  </Button>
                </div>
              </CardContent>
            </Card>
          )}

          <div className="grid gap-5 lg:grid-cols-[232px_minmax(0,1fr)]">
            <Card className="h-fit gap-3 py-4 lg:sticky lg:top-20">
              <CardHeader className="flex flex-row items-center justify-between gap-2 pb-0">
                <CardTitle className="text-sm">目录</CardTitle>
                <Button
                  type="button"
                  variant={showNewFolder ? 'secondary' : 'ghost'}
                  size="xs"
                  onClick={openNewFolderForm}
                  className="h-6 px-2 text-xs"
                >
                  <FolderPlus className="size-3.5" />
                  新建
                </Button>
              </CardHeader>
              <CardContent className="space-y-3">
                {showNewFolder && (
                  <form onSubmit={createFolder} className="panel-enter space-y-2 rounded-lg border bg-muted/30 p-2.5">
                    <Label htmlFor="ws-new-folder" className="text-[11px] text-muted-foreground">
                      输入目录路径
                    </Label>
                    <Input
                      id="ws-new-folder"
                      value={folderPath}
                      onChange={e => setFolderPath(e.target.value)}
                      placeholder="例如：项目/素材"
                      maxLength={200}
                      disabled={Boolean(action)}
                      autoFocus
                      required
                      className="h-7 text-xs"
                    />
                    <div className="flex items-center gap-1.5">
                      <Button type="submit" size="xs" className="flex-1" disabled={Boolean(action)}>
                        创建
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="xs"
                        onClick={() => {
                          setShowNewFolder(false)
                          setFolderPath('')
                        }}
                      >
                        取消
                      </Button>
                    </div>
                  </form>
                )}

                <nav className="max-h-[420px] space-y-0.5 overflow-y-auto pr-1" aria-label="目录列表">
                  <button
                    type="button"
                    onClick={() => selectFolder(null)}
                    className={`flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-xs transition-colors duration-150 cursor-pointer ${
                      folderFilter === null
                        ? 'bg-secondary font-medium text-foreground ring-1 ring-border/80'
                        : 'text-muted-foreground hover:bg-muted/70 hover:text-foreground'
                    }`}
                  >
                    <FolderOpen className="size-3.5 shrink-0" />
                    <span>全部图片</span>
                  </button>
                  <button
                    type="button"
                    onClick={() => selectFolder('')}
                    className={`flex w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-xs transition-colors duration-150 cursor-pointer ${
                      folderFilter === ''
                        ? 'bg-secondary font-medium text-foreground ring-1 ring-border/80'
                        : 'text-muted-foreground hover:bg-muted/70 hover:text-foreground'
                    }`}
                  >
                    <Folder className="size-3.5 shrink-0" />
                    <span>根目录</span>
                  </button>
                  {folderTree.length > 0 && (
                    <div className="mt-1.5 border-t pt-1.5 space-y-0.5">
                      {renderTreeNodes(folderTree)}
                    </div>
                  )}
                </nav>
              </CardContent>
            </Card>

            <div className="min-w-0 space-y-4">
              <Card className="relative overflow-hidden">
                {loadingImages && <div className="loading-bar absolute inset-x-0 top-0" aria-hidden="true" />}
                <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2">
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    {filteredImages.length > 0 && (
                      <Checkbox
                        checked={allFilteredSelected}
                        aria-label="全选当前图片"
                        onCheckedChange={toggleAllFiltered}
                      />
                    )}
                    {folderBreadcrumbs.length > 0 ? (
                      <nav className="flex min-w-0 flex-wrap items-center gap-1 text-sm" aria-label="目录面包屑">
                        <button
                          type="button"
                          onClick={() => selectFolder(null)}
                          className="rounded px-1 py-0.5 text-xs text-muted-foreground transition-colors hover:bg-muted hover:text-foreground cursor-pointer"
                        >
                          全部图片
                        </button>
                        {folderBreadcrumbs.map((crumb, index) => {
                          const isLast = index === folderBreadcrumbs.length - 1
                          return (
                            <span key={crumb.path} className="inline-flex items-center gap-1 min-w-0">
                              <ChevronRight className="size-3.5 shrink-0 text-muted-foreground" />
                              {isLast ? (
                                <span className="truncate font-mono text-sm font-semibold text-foreground">
                                  {crumb.label}
                                </span>
                              ) : (
                                <button
                                  type="button"
                                  onClick={() => selectFolder(crumb.path)}
                                  className="truncate rounded px-1 py-0.5 font-mono text-xs text-muted-foreground transition-colors hover:bg-muted hover:text-foreground cursor-pointer"
                                >
                                  {crumb.label}
                                </button>
                              )}
                            </span>
                          )
                        })}
                      </nav>
                    ) : (
                      <CardTitle className="text-base">
                        {folderFilter === null ? '全部图片' : '根目录'}
                      </CardTitle>
                    )}
                    {hasLoadedImages && (
                      <Badge variant="outline" className="font-mono text-[11px] font-normal tabular-nums">
                        {searchQuery.trim() ? `${filteredImages.length} / ${images.length}` : `${images.length}`} 张
                      </Badge>
                    )}
                  </div>

                  <div className="flex flex-wrap items-center gap-2">
                    <div className="relative w-40 sm:w-48">
                      <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
                      <Input
                        type="search"
                        value={searchQuery}
                        onChange={e => setSearchQuery(e.target.value)}
                        placeholder="过滤图片名..."
                        aria-label="过滤当前列表图片"
                        className="h-7 pl-7 pr-6 text-xs"
                      />
                      {searchQuery && (
                        <button
                          type="button"
                          aria-label="清空过滤"
                          onClick={() => setSearchQuery('')}
                          className="absolute top-1/2 right-1.5 -translate-y-1/2 rounded p-0.5 text-muted-foreground hover:text-foreground cursor-pointer"
                        >
                          <X className="size-3" />
                        </button>
                      )}
                    </div>

                    <div className="inline-flex items-center rounded-md border bg-muted/40 p-0.5" role="group" aria-label="视图模式">
                      <button
                        type="button"
                        onClick={() => changeViewMode('grid')}
                        aria-pressed={viewMode === 'grid'}
                        title="网格视图"
                        className={`inline-flex items-center gap-1 rounded px-2 py-1 text-xs transition-colors cursor-pointer ${
                          viewMode === 'grid'
                            ? 'bg-background font-medium text-foreground shadow-2xs'
                            : 'text-muted-foreground hover:text-foreground'
                        }`}
                      >
                        <LayoutGrid className="size-3.5" />
                        <span className="hidden sm:inline">网格</span>
                      </button>
                      <button
                        type="button"
                        onClick={() => changeViewMode('list')}
                        aria-pressed={viewMode === 'list'}
                        title="列表视图"
                        className={`inline-flex items-center gap-1 rounded px-2 py-1 text-xs transition-colors cursor-pointer ${
                          viewMode === 'list'
                            ? 'bg-background font-medium text-foreground shadow-2xs'
                            : 'text-muted-foreground hover:text-foreground'
                        }`}
                      >
                        <List className="size-3.5" />
                        <span className="hidden sm:inline">列表</span>
                      </button>
                    </div>
                  </div>
                </CardHeader>

                <CardContent className="space-y-4">
                  <div
                    onDragOver={event => {
                      event.preventDefault()
                      if (!action) setDragActive(true)
                    }}
                    onDragLeave={event => {
                      const next = event.relatedTarget as Node | null
                      if (next && event.currentTarget.contains(next)) return
                      setDragActive(false)
                    }}
                    onDrop={event => {
                      event.preventDefault()
                      setDragActive(false)
                      if (action || !event.dataTransfer?.files?.length) return
                      void uploadFiles(Array.from(event.dataTransfer.files))
                    }}
                    className={`flex flex-col gap-2.5 rounded-xl border border-dashed p-3 transition-[border-color,background-color] duration-150 sm:flex-row sm:items-center ${
                      dragActive ? 'border-foreground bg-muted/70' : 'border-border bg-muted/20'
                    }`}
                  >
                    <input
                      id="ws-upload-file"
                      ref={uploadInputRef}
                      type="file"
                      accept="image/*,.tif,.tiff"
                      multiple
                      disabled={Boolean(action)}
                      className="sr-only"
                      onChange={e => {
                        const list = e.target.files ? Array.from(e.target.files) : []
                        e.target.value = ''
                        if (list.length > 0) void uploadFiles(list)
                      }}
                    />

                    <div className="shrink-0 sm:w-40">
                      <Select
                        value={uploadFolder || ROOT_SENTINEL}
                        onValueChange={v => setUploadFolder(v === ROOT_SENTINEL ? '' : v)}
                        disabled={Boolean(action)}
                      >
                        <SelectTrigger size="sm" aria-label="目标目录" className="w-full text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value={ROOT_SENTINEL}>根目录</SelectItem>
                          {folders.filter(folder => !folder.browse_only).map(folder => (
                            <SelectItem key={folder.path} value={folder.path}>{folder.path}</SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>

                    <button
                      type="button"
                      disabled={Boolean(action)}
                      onClick={() => uploadInputRef.current?.click()}
                      className="flex min-w-0 flex-1 items-center gap-2 rounded-lg border bg-background/80 px-3 py-1.5 text-left text-xs text-muted-foreground transition-colors hover:border-foreground/30 hover:text-foreground disabled:opacity-60 cursor-pointer"
                    >
                      {action === 'upload' ? (
                        <Loader2 className="size-3.5 shrink-0 animate-spin text-foreground" />
                      ) : (
                        <ImagePlus className="size-3.5 shrink-0" />
                      )}
                      <span className="truncate">
                        {action === 'upload'
                          ? (uploadStatus || '正在上传...')
                          : dragActive
                            ? '松开即可上传到所选目录'
                            : '点击选择原图即刻上传，或拖入文件 / Ctrl+V 粘贴截图'}
                      </span>
                    </button>

                    <Button
                      type="button"
                      size="sm"
                      disabled={Boolean(action)}
                      onClick={() => uploadInputRef.current?.click()}
                      className="shrink-0"
                    >
                      {action === 'upload' ? <Loader2 className="size-3.5 animate-spin" /> : <Upload className="size-3.5" />}
                      {action === 'upload' ? '上传中...' : '选择并上传'}
                    </Button>
                  </div>

                  {libraryError && (
                    <Alert variant="destructive">
                      <AlertCircle className="size-4" />
                      <AlertDescription>{libraryError}</AlertDescription>
                    </Alert>
                  )}

                  {filteredImages.length === 0 ? (
                    <p className="py-12 text-center text-sm text-muted-foreground" role="status">
                      {loadingImages
                        ? '正在加载图片...'
                        : images.length > 0
                          ? '没有匹配当前筛选词的图片'
                          : '此目录还没有图片，可拖拽、粘贴或点击上方上传'}
                    </p>
                  ) : viewMode === 'grid' ? (
                    <div className={`grid grid-cols-2 gap-3 transition-opacity duration-150 sm:grid-cols-3 ${loadingImages ? 'opacity-65' : 'opacity-100'}`}>
                      {filteredImages.map(image => {
                        const webpURL = image.webp_url
                        const isChecked = selectedIds.has(image.id)
                        const isSelecting = selectedIds.size > 0
                        const deletable = canDeleteAsset(image, isAdmin)
                        return (
                          <article
                            key={image.id}
                            className={`group relative flex flex-col overflow-hidden rounded-xl border bg-card transition-[border-color,box-shadow,transform] duration-200 ${
                              isChecked ? 'ring-2 ring-foreground' : 'hover:-translate-y-0.5 hover:border-foreground/25 hover:shadow-sm'
                            }`}
                          >
                            <div className="checker-well relative aspect-[4/3] w-full overflow-hidden border-b">
                              <div
                                className="absolute top-2 left-2 z-10 rounded-md bg-background/90 p-1 shadow-xs backdrop-blur-xs"
                                onClick={event => event.stopPropagation()}
                              >
                                <Checkbox
                                  checked={isChecked}
                                  aria-label={`选择 ${image.filename}`}
                                  onPointerDown={event => { shiftHeldRef.current = event.shiftKey }}
                                  onCheckedChange={() => {
                                    const shift = shiftHeldRef.current
                                    shiftHeldRef.current = false
                                    toggleSelectedId(image.id, shift)
                                  }}
                                />
                              </div>
                              <button
                                type="button"
                                onClick={event => {
                                  if (isSelecting || event.shiftKey) {
                                    toggleSelectedId(image.id, event.shiftKey)
                                    return
                                  }
                                  selectImage(image)
                                }}
                                aria-label={isSelecting ? `切换选择 ${image.filename}` : `查看 ${image.filename} 详情`}
                                title={isSelecting ? '点击勾选（支持 Shift 连选），点击文件名查看详情' : `查看 ${image.filename} 详情`}
                                className="block h-full w-full cursor-pointer"
                              >
                                <FadeImage
                                  src={workspaceThumbURL(image)}
                                  fallbackSrc={image.url}
                                  alt={image.filename}
                                  className="h-full w-full object-cover transition-transform duration-300 group-hover:scale-[1.04]"
                                />
                              </button>
                              <Badge
                                variant="secondary"
                                className="pointer-events-none absolute top-2 right-2 bg-background/85 px-1.5 py-0 text-[10px] backdrop-blur-xs"
                              >
                                {image.legacy ? '旧图' : image.image_id ? '变体' : '原图'}
                              </Badge>
                            </div>
                            <div className="flex flex-1 flex-col justify-between gap-2 p-2.5">
                              <div className="min-w-0">
                                <button
                                  type="button"
                                  onClick={() => selectImage(image)}
                                  title={image.filename}
                                  className="block max-w-full truncate text-left text-xs font-medium text-foreground underline-offset-4 hover:underline cursor-pointer"
                                >
                                  {image.filename}
                                </button>
                                <p className="mt-0.5 truncate font-mono text-[11px] text-muted-foreground tabular-nums">
                                  {image.folder || '根目录'} · {formatSize(image.size_bytes)}
                                </p>
                              </div>
                              <div className="flex items-center justify-between gap-1 border-t pt-2">
                                <div className="flex flex-wrap items-center gap-0.5">
                                  {webpURL !== image.url && (
                                    <Button
                                      type="button"
                                      size="xs"
                                      variant="ghost"
                                      className="h-6 px-1.5 text-[11px]"
                                      onClick={() => void copy(image.url, `url-${image.id}`)}
                                    >
                                      {copiedKey === `url-${image.id}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                                      {copiedKey === `url-${image.id}` ? '已复制' : '链接'}
                                    </Button>
                                  )}
                                  {webpURL && (
                                    <Button
                                      type="button"
                                      size="xs"
                                      variant="ghost"
                                      className="h-6 px-1.5 text-[11px]"
                                      onClick={() => void copy(new URL(webpURL, window.location.href).href, `webp-${image.id}`, '已复制 WebP 链接')}
                                    >
                                      {copiedKey === `webp-${image.id}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                                      {copiedKey === `webp-${image.id}` ? '已复制' : 'WebP'}
                                    </Button>
                                  )}
                                </div>
                                {deletable && (
                                  <Button
                                    type="button"
                                    size="icon-xs"
                                    variant="destructive-ghost"
                                    className="size-6 shrink-0"
                                    disabled={Boolean(action) || loadingImages}
                                    aria-label={`删除 ${image.filename}`}
                                    title="删除"
                                    onClick={() => void removeOne(image)}
                                  >
                                    <Trash2 className="size-3.5" />
                                  </Button>
                                )}
                              </div>
                            </div>
                          </article>
                        )
                      })}
                    </div>
                  ) : (
                    <ul className={`divide-y rounded-xl border transition-opacity duration-150 ${loadingImages ? 'opacity-65' : 'opacity-100'}`}>
                      {filteredImages.map(image => {
                        const webpURL = image.webp_url
                        const isChecked = selectedIds.has(image.id)
                        const deletable = canDeleteAsset(image, isAdmin)
                        return (
                          <li
                            key={image.id}
                            className={`flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5 transition-colors duration-150 hover:bg-muted/35 ${
                              isChecked ? 'bg-muted/45' : ''
                            }`}
                          >
                            <div className="flex min-w-0 flex-1 items-center gap-3">
                              <Checkbox
                                checked={isChecked}
                                aria-label={`选择 ${image.filename}`}
                                onPointerDown={event => { shiftHeldRef.current = event.shiftKey }}
                                onCheckedChange={() => {
                                  const shift = shiftHeldRef.current
                                  shiftHeldRef.current = false
                                  toggleSelectedId(image.id, shift)
                                }}
                              />
                              <button
                                type="button"
                                onClick={() => selectImage(image)}
                                aria-label={`查看 ${image.filename} 详情`}
                                className="checker-well size-11 shrink-0 overflow-hidden rounded-md border transition-transform duration-150 hover:scale-105 cursor-pointer"
                              >
                                <FadeImage
                                  src={workspaceThumbURL(image)}
                                  fallbackSrc={image.url}
                                  alt={image.filename}
                                  className="h-full w-full object-cover"
                                />
                              </button>
                              <div className="min-w-0 flex-1">
                                <button
                                  type="button"
                                  onClick={() => selectImage(image)}
                                  className="block max-w-full truncate text-left text-sm font-medium text-foreground underline-offset-4 hover:underline cursor-pointer"
                                >
                                  {image.filename}
                                </button>
                                <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                                  <Badge variant={image.image_id ? 'outline' : 'secondary'} className="text-[10px] py-0">
                                    {image.legacy ? '旧图' : image.image_id ? '预生成版本' : '原图'}
                                  </Badge>
                                  <span className="font-mono">{image.folder || '根目录'}</span>
                                  <span>·</span>
                                  <span className="font-mono tabular-nums">{formatSize(image.size_bytes)}</span>
                                </div>
                              </div>
                            </div>
                            <div className="flex flex-wrap items-center gap-1">
                              {webpURL !== image.url && (
                                <Button
                                  type="button"
                                  size="xs"
                                  variant="outline"
                                  onClick={() => void copy(image.url, `url-${image.id}`)}
                                >
                                  {copiedKey === `url-${image.id}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                                  {copiedKey === `url-${image.id}` ? '已复制' : '复制链接'}
                                </Button>
                              )}
                              {webpURL && (
                                <Button
                                  type="button"
                                  size="xs"
                                  variant="outline"
                                  onClick={() => void copy(new URL(webpURL, window.location.href).href, `webp-${image.id}`, '已复制 WebP 链接')}
                                >
                                  {copiedKey === `webp-${image.id}` ? <Check className="size-3" /> : <Copy className="size-3" />}
                                  {copiedKey === `webp-${image.id}` ? '已复制' : '复制 WebP'}
                                </Button>
                              )}
                              {deletable && (
                                <Button
                                  type="button"
                                  size="icon-xs"
                                  variant="destructive-ghost"
                                  disabled={Boolean(action) || loadingImages}
                                  aria-label={`删除 ${image.filename}`}
                                  title="删除"
                                  onClick={() => void removeOne(image)}
                                >
                                  <Trash2 className="size-3.5" />
                                </Button>
                              )}
                            </div>
                          </li>
                        )
                      })}
                    </ul>
                  )}

                  {cursor && (
                    <div className="text-center">
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        disabled={loadingImages}
                        onClick={() => void loadImages(owner, folderFilter, true)}
                      >
                        {loadingImages && <Loader2 className="size-3.5 animate-spin" />}
                        加载更多
                      </Button>
                    </div>
                  )}
                </CardContent>
              </Card>
            </div>
          </div>

          {selectedAssets.length > 0 && (
            <div className="sticky bottom-4 z-30 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-foreground/25 bg-card/95 px-4 py-3 text-xs shadow-lg backdrop-blur-md">
              <span className="font-medium tabular-nums">
                已选 {selectedAssets.length} 张 · {formatSize(selectedTotalSize)}
              </span>
              <div className="flex flex-wrap items-center gap-2">
                <Button
                  type="button"
                  size="xs"
                  variant="outline"
                  onClick={() => void copy(selectedAssets.map(item => item.url).join('\n'), 'batch-url', `已复制 ${selectedAssets.length} 条链接`)}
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
                      selectedAssets.map(item => `![${item.filename}](${item.url})`).join('\n'),
                      'batch-md',
                      `已复制 ${selectedAssets.length} 条 Markdown`
                    )
                  }
                >
                  {copiedKey === 'batch-md' ? <Check className="size-3" /> : <Copy className="size-3" />}
                  {copiedKey === 'batch-md' ? '已复制' : 'Markdown'}
                </Button>
                {deletableSelected.length > 0 && (
                  <Button
                    type="button"
                    size="xs"
                    variant="destructive"
                    disabled={Boolean(action) || loadingImages}
                    onClick={() => void removeSelected()}
                  >
                    {action === 'delete' ? <Loader2 className="size-3 animate-spin" /> : <Trash2 className="size-3" />}
                    {action === 'delete'
                      ? '删除中...'
                      : `批量删除${deletableSelected.length < selectedAssets.length ? ` (${deletableSelected.length})` : ''}`}
                  </Button>
                )}
                <Button
                  type="button"
                  size="xs"
                  variant="ghost"
                  onClick={() => {
                    lastSelectedIdRef.current = null
                    setSelectedIds(new Set())
                  }}
                >
                  取消选择
                </Button>
              </div>
            </div>
          )}
        </>
      )}

      {/* API Access Token Dialog */}
      <Dialog open={showTokenDialog} onOpenChange={setShowTokenDialog}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              <KeyRound className="size-4" />
              API 访问令牌
            </DialogTitle>
            <DialogDescription>
              Bearer 令牌拥有当前账号的图片库操作权限，新生成的令牌仅显示一次。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="flex flex-wrap items-center gap-2">
              <Button type="button" size="sm" disabled={tokenBusy} onClick={() => void changeToken(false)}>
                {tokenBusy && <Loader2 className="size-3.5 animate-spin" />}
                {me.has_token ? '重新生成令牌' : '生成令牌'}
              </Button>
              {me.has_token && (
                <Button
                  type="button"
                  variant="destructive-ghost"
                  size="sm"
                  disabled={tokenBusy}
                  onClick={() => void changeToken(true)}
                >
                  撤销令牌
                </Button>
              )}
              <Button variant="link" size="sm" asChild>
                <a href={workspaceApi.openapiURL} target="_blank" rel="noopener noreferrer">
                  OpenAPI 规范
                  <ExternalLink className="size-3.5" />
                </a>
              </Button>
            </div>

            {token && (
              <div className="flex items-center gap-2">
                <Input
                  value={token}
                  readOnly
                  aria-label="新 API 令牌"
                  className="font-mono text-xs bg-muted/40"
                  onFocus={e => e.currentTarget.select()}
                />
                <Button type="button" size="sm" onClick={() => void copy(token, 'api-token', '已复制令牌')}>
                  {copiedKey === 'api-token' ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                  {copiedKey === 'api-token' ? '已复制' : '复制'}
                </Button>
              </div>
            )}
          </div>
        </DialogContent>
      </Dialog>

      {/* On-screen Image Inspector Dialog */}
      <Dialog
        open={Boolean(selected)}
        onOpenChange={open => {
          if (!open) {
            setSelected('')
            setSelectedVariantId(undefined)
          }
        }}
      >
        <DialogContent className="sm:max-w-4xl max-h-[90vh] overflow-y-auto p-5">
          <DialogHeader className="sr-only">
            <DialogTitle>图片详情</DialogTitle>
            <DialogDescription>查看原图、动态转换参数与预生成版本</DialogDescription>
          </DialogHeader>
          {selected && (
            <WorkspaceImageDetail
              id={selected}
              highlightVariantId={selectedVariantId}
              folders={folders}
              embedded
              isAdmin={isAdmin}
              positionLabel={
                selectedOriginalImages.length > 1 && selectedDetailIndex >= 0
                  ? `${selectedDetailIndex + 1} / ${selectedOriginalImages.length}`
                  : undefined
              }
              onPrev={selectedOriginalImages.length > 1 ? () => stepSelectedDetail(-1) : undefined}
              onNext={selectedOriginalImages.length > 1 ? () => stepSelectedDetail(1) : undefined}
              onNotice={onNotice}
              onRemoved={() => {
                setSelected('')
                setSelectedVariantId(undefined)
                invalidateCached(`ws:images:${owner}:`)
                invalidateCached(`ws:folders:${owner}`)
                invalidateCached('ws:me')
                void Promise.all([loadFolders(owner, true), loadImages(owner, folderFilter, false, true), loadAccounts(true)])
              }}
              onChanged={() => {
                invalidateCached(`ws:images:${owner}:`)
                invalidateCached('ws:me')
                void Promise.all([loadImages(owner, folderFilter, false, true), loadAccounts(true)])
              }}
            />
          )}
        </DialogContent>
      </Dialog>
    </div>
  )
}
