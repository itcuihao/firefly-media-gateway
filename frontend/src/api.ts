// API client and configuration utilities for Firefly Media Gateway

export class ApiError extends Error {
  status: number
  constructor(message: string, status: number) {
    super(message)
    this.status = status
    this.name = 'ApiError'
  }
}

export function buildPosterUrl(asset: MediaAsset): string {
  const raw = asset.publicUrl || `/media/${asset.mediaId}`
  const qIdx = raw.indexOf('?')
  const base = qIdx >= 0 ? raw.slice(0, qIdx) : raw
  const query = qIdx >= 0 ? raw.slice(qIdx) : ''
  const stripped = base.replace(/\/(stream|poster)$/, '').replace(/\.[a-z0-9]+$/i, '')
  return `${stripped}/poster${query}`
}

export interface MediaAsset {
  mediaId: string
  provider: string
  publicUrl: string
  mimeType: string
  sizeBytes: number
  sha256?: string
  project: string
  usage: string
  status: string
  createdAt: string
  updatedAt: string
  deletedAt?: string
  isChunked?: boolean
  chunkCount?: number
}

export interface HealthInfo {
  status: string
  total_files?: number
  total_size?: number
  storage_driver?: string
  is_private?: boolean
  database_driver?: string
  rules_count?: number
  worker_url?: string
  commit?: string
}

export interface MediaTypeStats {
  count: number
  bytes: number
  percent: number
}

export interface MediaStats {
  total_count: number
  total_bytes: number
  images: MediaTypeStats
  videos: MediaTypeStats
  others: MediaTypeStats
}

// Global configuration helpers
export function getApiBaseUrl(): string {
  return localStorage.getItem('media_gateway_url') || ''
}

export function setApiBaseUrl(url: string) {
  localStorage.setItem('media_gateway_url', url.trim())
}

export function getApiToken(): string {
  return localStorage.getItem('media_gateway_token') || ''
}

export function setApiToken(token: string) {
  localStorage.setItem('media_gateway_token', token.trim())
}

export async function verifyAuth(): Promise<boolean> {
  const token = getApiToken()
  if (!token) return false
  try {
    const res = await apiRequest<{ authenticated: boolean }>('/api/v1/auth/verify')
    return !!res?.authenticated
  } catch {
    return false
  }
}

// Fetch wrapper with auth header injection
export function buildApiUrl(path: string): string {
  const baseUrl = getApiBaseUrl()
  if (!baseUrl) return path
  const cleanBase = baseUrl.endsWith('/') ? baseUrl.slice(0, -1) : baseUrl
  const cleanPath = path.startsWith('/') ? path : '/' + path
  return cleanBase + cleanPath
}

export function getAuthAndWorkerHeaders(): Record<string, string> {
  const headers: Record<string, string> = {}
  const token = getApiToken()
  if (token) {
    headers['Authorization'] = `Bearer ${token}`
  }
  const activeWorkerUrl = localStorage.getItem('active_worker_url') || ''
  const activeWorkerToken = localStorage.getItem('active_worker_token') || ''
  if (activeWorkerUrl) {
    headers['X-Worker-Base-URL'] = activeWorkerUrl
    headers['X-Worker-Auth-Token'] = activeWorkerToken
    headers['X-Storage-Mode'] = 'proxy'
  }
  return headers
}

export async function apiRequest<T = any>(
  path: string,
  options: RequestInit = {}
): Promise<T> {
  let url = buildApiUrl(path)

  // Prevent dynamic GET API requests from being cached by browser or CDN
  const method = (options.method || 'GET').toUpperCase()
  if (method === 'GET') {
    const separator = url.includes('?') ? '&' : '?'
    url = `${url}${separator}_t=${Date.now()}`
  }

  const headers = new Headers(options.headers || {})
  const extraHeaders = getAuthAndWorkerHeaders()
  for (const [k, v] of Object.entries(extraHeaders)) {
    headers.set(k, v)
  }

  const resp = await fetch(url, {
    ...options,
    headers,
  })

  if (!resp.ok) {
    let errMsg = `Request failed with status ${resp.status}`
    try {
      const errData = await resp.json()
      if (errData.error) {
        errMsg = errData.error
      }
    } catch (_) {}
    throw new ApiError(errMsg, resp.status)
  }

  // Handle empty responses
  if (resp.status === 204) {
    return {} as T
  }

  return await resp.json()
}

// Robust clipboard copy with fallback for non-HTTPS and mobile web views
export async function copyToClipboard(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch (_) {}
  }
  try {
    const textArea = document.createElement('textarea')
    textArea.value = text
    textArea.style.position = 'fixed'
    textArea.style.top = '0'
    textArea.style.left = '0'
    textArea.style.width = '2em'
    textArea.style.height = '2em'
    textArea.style.padding = '0'
    textArea.style.border = 'none'
    textArea.style.outline = 'none'
    textArea.style.boxShadow = 'none'
    textArea.style.background = 'transparent'
    document.body.appendChild(textArea)
    textArea.focus()
    textArea.select()
    const successful = document.execCommand('copy')
    document.body.removeChild(textArea)
    return successful
  } catch (_) {
    return false
  }
}

export interface UploadProgressInfo {
  percent: number
  loadedBytes: number
  totalBytes: number
  speedBps: number
  stage: string
  chunkIndex?: number
  totalChunks?: number
  duplicated?: boolean
}

async function computeFileSHA256(file: File): Promise<string> {
  if (typeof crypto === 'undefined' || !crypto.subtle) return ''
  // Compute client-side SHA-256 for files up to 200MB to enable 0-byte instant deduplication
  if (file.size > 200 * 1024 * 1024) return ''
  try {
    const buffer = await file.arrayBuffer()
    const hashBuffer = await crypto.subtle.digest('SHA-256', buffer)
    const hashArray = Array.from(new Uint8Array(hashBuffer))
    return hashArray.map(b => b.toString(16).padStart(2, '0')).join('')
  } catch (_) {
    return ''
  }
}

function sendXhrWithProgress<T = any>(options: {
  url: string
  method: string
  headers: Record<string, string>
  body: Document | XMLHttpRequestBodyInit | null
  onUploadProgress?: (loaded: number, total: number) => void
  signal?: AbortSignal
  timeoutMs?: number
}): Promise<T> {
  return new Promise((resolve, reject) => {
    if (options.signal?.aborted) {
      reject(new ApiError('上传已取消', 499))
      return
    }

    const xhr = new XMLHttpRequest()
    xhr.open(options.method, options.url, true)
    if (options.timeoutMs && options.timeoutMs > 0) {
      xhr.timeout = options.timeoutMs
    }

    for (const [k, v] of Object.entries(options.headers)) {
      xhr.setRequestHeader(k, v)
    }

    const onAbort = () => {
      xhr.abort()
      reject(new ApiError('上传已取消', 499))
    }
    options.signal?.addEventListener('abort', onAbort, { once: true })

    if (xhr.upload && options.onUploadProgress) {
      xhr.upload.onprogress = (e) => {
        if (e.lengthComputable) {
          options.onUploadProgress!(e.loaded, e.total)
        }
      }
    }

    xhr.onload = () => {
      options.signal?.removeEventListener('abort', onAbort)
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(xhr.responseText ? JSON.parse(xhr.responseText) : ({} as T))
        } catch (err) {
          reject(new ApiError('解析响应失败', xhr.status))
        }
      } else {
        let errMsg = `请求失败 (HTTP ${xhr.status})`
        try {
          const parsed = JSON.parse(xhr.responseText)
          if (parsed?.error) errMsg = parsed.error
        } catch (_) {}
        reject(new ApiError(errMsg, xhr.status))
      }
    }

    xhr.onerror = () => {
      options.signal?.removeEventListener('abort', onAbort)
      reject(new ApiError('网络传输错误，请检查网络连接', 0))
    }

    xhr.ontimeout = () => {
      options.signal?.removeEventListener('abort', onAbort)
      reject(new ApiError('上传请求超时，请检查网络', 408))
    }

    xhr.send(options.body)
  })
}

export async function uploadMediaWithProgress(options: {
  file: File
  project: string
  usage: string
  noResize?: boolean
  onProgress?: (info: UploadProgressInfo) => void
  signal?: AbortSignal
}): Promise<MediaAsset> {
  const { file, project, usage, noResize, onProgress, signal } = options
  const totalBytes = file.size
  const startTime = performance.now()

  const calcSpeed = (loaded: number) => {
    const elapsedSec = Math.max((performance.now() - startTime) / 1000, 0.1)
    return Math.round(loaded / elapsedSec)
  }

  let sha256 = ''
  if (totalBytes <= 200 * 1024 * 1024 && typeof crypto !== 'undefined' && crypto.subtle) {
    onProgress?.({
      percent: 1,
      loadedBytes: 0,
      totalBytes,
      speedBps: 0,
      stage: '正在计算文件指纹 (秒传预检)...',
    })
    sha256 = await computeFileSHA256(file)
  }

  interface InitUploadResponse {
    duplicated: boolean
    asset?: MediaAsset
    uploadId?: string
    chunkSize?: number
    totalChunks?: number
  }

  // Only the single multipart endpoint accepts the no_resize option.
  if (noResize || totalBytes <= 5 * 1024 * 1024) {
    const form = new FormData()
    if (project) form.append('project', project)
    if (usage) form.append('usage', usage)
    if (noResize) form.append('no_resize', 'true')
    form.append('file', file)

    const headers: Record<string, string> = { ...getAuthAndWorkerHeaders() }
    if (sha256) {
      headers['X-Content-SHA256'] = sha256
    }

    const asset = await sendXhrWithProgress<MediaAsset>({
      url: buildApiUrl('/api/v1/media/upload'),
      method: 'POST',
      headers,
      body: form,
      signal,
      onUploadProgress: (loaded, total) => {
        const actualTotal = total || totalBytes
        const percent = actualTotal > 0 ? Math.min(96, Math.floor((loaded / actualTotal) * 96)) : 50
        onProgress?.({
          percent,
          loadedBytes: loaded,
          totalBytes: actualTotal,
          speedBps: calcSpeed(loaded),
          stage: loaded >= actualTotal ? '正在同步至存储节点...' : '正在上传文件数据...',
        })
      },
    })

    onProgress?.({
      percent: 100,
      loadedBytes: totalBytes,
      totalBytes,
      speedBps: calcSpeed(totalBytes),
      stage: '上传完成！',
    })
    return asset
  }

  // Try chunked session API (> 5MB: supports 0-byte deduplication & resumable chunk retries)
  let initData: InitUploadResponse | null = null
  try {
    initData = await apiRequest<InitUploadResponse>('/api/v1/media/upload/init', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        project,
        usage,
        fileName: file.name,
        mimeType: file.type || 'application/octet-stream',
        sizeBytes: totalBytes,
        sha256,
      }),
      signal,
    })
  } catch (err: any) {
    // If client aborted or server rejected validation (400/401/413), rethrow immediately
    if (err?.status === 400 || err?.status === 401 || err?.status === 413 || signal?.aborted) {
      throw err
    }
    initData = null
  }

  if (initData?.duplicated && initData.asset) {
    onProgress?.({
      percent: 100,
      loadedBytes: totalBytes,
      totalBytes,
      speedBps: totalBytes,
      stage: '⚡ 秒传成功！已复用相同指纹资源',
      duplicated: true,
    })
    return initData.asset
  }

  if (initData?.uploadId && initData.chunkSize && initData.totalChunks) {
    const { uploadId, chunkSize, totalChunks } = initData
    const chunkLoaded = new Array<number>(totalChunks).fill(0)
    let completedChunks = 0

    const reportProgress = (activeIdx: number, stageOverride?: string) => {
      const loadedBytes = chunkLoaded.reduce((acc, v) => acc + v, 0)
      const rawPercent = totalBytes > 0 ? Math.floor((loadedBytes / totalBytes) * 90) : 90
      const percent = Math.min(90, Math.max(1, rawPercent))
      onProgress?.({
        percent,
        loadedBytes,
        totalBytes,
        speedBps: calcSpeed(loadedBytes),
        stage:
          stageOverride ||
          (totalChunks > 1
            ? `正在上传分片 (${completedChunks + 1}/${totalChunks})...`
            : '正在上传文件数据...'),
        chunkIndex: activeIdx + 1,
        totalChunks,
      })
    }

    const uploadSingleChunkWithRetry = async (index: number) => {
      const start = index * chunkSize
      const end = Math.min(start + chunkSize, totalBytes)
      const chunkLen = end - start
      const blob = file.slice(start, end)
      const maxAttempts = 3

      for (let attempt = 1; attempt <= maxAttempts; attempt++) {
        try {
          await sendXhrWithProgress({
            url: buildApiUrl(`/api/v1/media/upload/${encodeURIComponent(uploadId)}/chunk?index=${index}`),
            method: 'POST',
            headers: {
              ...getAuthAndWorkerHeaders(),
              'Content-Type': 'application/octet-stream',
            },
            body: blob,
            signal,
            timeoutMs: 60_000,
            onUploadProgress: (loaded) => {
              chunkLoaded[index] = Math.min(loaded, chunkLen)
              if (loaded >= chunkLen && totalChunks > 1) {
                reportProgress(index, `正在确认分片 (${index + 1}/${totalChunks})...`)
              } else {
                reportProgress(index)
              }
            },
          })
          chunkLoaded[index] = chunkLen
          completedChunks++
          reportProgress(
            index,
            completedChunks >= totalChunks
              ? '分片已全部送达，准备同步存储...'
              : `已完成分片 (${completedChunks}/${totalChunks})...`
          )
          return
        } catch (err: any) {
          const nonRetryable =
            signal?.aborted ||
            err?.status === 499 ||
            err?.status === 400 ||
            err?.status === 401 ||
            err?.status === 403 ||
            err?.status === 404 ||
            err?.status === 413 ||
            err?.status === 415 ||
            err?.status === 422
          if (nonRetryable || attempt === maxAttempts) {
            throw err
          }
          chunkLoaded[index] = 0
          reportProgress(index, `分片 ${index + 1}/${totalChunks} 连接抖动，正在重试 (${attempt + 1}/${maxAttempts})...`)
          await new Promise((r) => setTimeout(r, 800 * attempt))
        }
      }
    }

    // Sequential 5MB chunks avoid splitting weak mobile uplink bandwidth and prevent long stalls at 30MB / 95%.
    for (let index = 0; index < totalChunks; index++) {
      await uploadSingleChunkWithRetry(index)
    }

    onProgress?.({
      percent: 92,
      loadedBytes: totalBytes,
      totalBytes,
      speedBps: calcSpeed(totalBytes),
      stage: totalChunks > 1 ? '正在提交后台合成与存储同步...' : '正在同步至存储节点...',
      chunkIndex: totalChunks,
      totalChunks,
    })

    interface UploadStatusResponse {
      uploadId: string
      status: 'uploading' | 'processing' | 'completed' | 'failed'
      receivedChunks?: number
      totalChunks?: number
      storageChunksDone?: number
      storageChunksTotal?: number
      asset?: MediaAsset
      error?: string
    }

    // Call async complete so mobile screen locks / Cloudflare 100s timeouts never abort backend storage sync.
    let asset: MediaAsset | null = null
    let statusResp: UploadStatusResponse | null = null
    for (let attempt = 1; attempt <= 2; attempt++) {
      try {
        const res = await apiRequest<MediaAsset & Partial<UploadStatusResponse>>(
          `/api/v1/media/upload/${encodeURIComponent(uploadId)}/complete?async=true`,
          { method: 'POST', signal }
        )
        if (res?.mediaId) {
          asset = res as MediaAsset
        } else {
          statusResp = res as UploadStatusResponse
        }
        break
      } catch (err: any) {
        const transient =
          err?.status === 0 ||
          err?.status === 408 ||
          err?.status === 502 ||
          err?.status === 503 ||
          err?.status === 504 ||
          err?.status === 524
        if (signal?.aborted || err?.status === 499 || !transient || attempt === 2) {
          throw err
        }
        await new Promise((r) => setTimeout(r, 1500))
      }
    }

    if (!asset && statusResp) {
      if (statusResp.status === 'completed' && statusResp.asset) {
        asset = statusResp.asset
      } else if (statusResp.status === 'failed') {
        throw new ApiError(statusResp.error || '服务端合成失败', 500)
      } else {
        let pollErrors = 0
        const maxPollErrors = 5
        const pollStart = Date.now()
        const maxPollMs = 15 * 60 * 1000
        while (!asset) {
          if (signal?.aborted) {
            throw new ApiError('已停止等待，后台仍会继续同步至存储', 499)
          }
          if (Date.now() - pollStart > maxPollMs) {
            throw new ApiError('等待存储同步超时，请稍后刷新媒体库查看', 504)
          }
          const done = statusResp.storageChunksDone || 0
          const total = statusResp.storageChunksTotal || 0
          const syncPct = total > 0 ? 92 + Math.min(7, Math.floor((done / total) * 7)) : 93
          onProgress?.({
            percent: syncPct,
            loadedBytes: totalBytes,
            totalBytes,
            speedBps: calcSpeed(totalBytes),
            stage: total > 0 ? `正在同步至存储节点 (${done}/${total})...` : '正在同步至存储节点...',
            chunkIndex: totalChunks,
            totalChunks,
          })
          await new Promise((r) => setTimeout(r, 1500))
          try {
            statusResp = await apiRequest<UploadStatusResponse>(
              `/api/v1/media/upload/${encodeURIComponent(uploadId)}/status`,
              { method: 'GET', signal }
            )
            pollErrors = 0
            if (statusResp.status === 'completed' && statusResp.asset) {
              asset = statusResp.asset
              break
            }
            if (statusResp.status === 'failed') {
              throw new ApiError(statusResp.error || '服务端合成失败', 500)
            }
          } catch (err: any) {
            if (signal?.aborted || err?.status === 499 || err?.status === 404 || err?.status === 500) {
              throw err
            }
            pollErrors++
            if (pollErrors >= maxPollErrors) {
              throw new ApiError('查询同步状态失败，请稍后刷新媒体库查看', err?.status || 0)
            }
          }
        }
      }
    }

    if (!asset) {
      throw new ApiError('服务端合成响应为空', 500)
    }

    onProgress?.({
      percent: 100,
      loadedBytes: totalBytes,
      totalBytes,
      speedBps: calcSpeed(totalBytes),
      stage: '上传完成！',
      chunkIndex: totalChunks,
      totalChunks,
    })
    return asset
  }

  // Fallback to single multipart upload with project & usage placed before file for streaming fast-path
  const form = new FormData()
  if (project) form.append('project', project)
  if (usage) form.append('usage', usage)
  form.append('file', file)

  const fallbackHeaders: Record<string, string> = { ...getAuthAndWorkerHeaders() }
  if (sha256) {
    fallbackHeaders['X-Content-SHA256'] = sha256
  }

  const asset = await sendXhrWithProgress<MediaAsset>({
    url: buildApiUrl('/api/v1/media/upload'),
    method: 'POST',
    headers: fallbackHeaders,
    body: form,
    signal,
    onUploadProgress: (loaded, total) => {
      const actualTotal = total || totalBytes
      const percent = actualTotal > 0 ? Math.min(96, Math.floor((loaded / actualTotal) * 96)) : 50
      onProgress?.({
        percent,
        loadedBytes: loaded,
        totalBytes: actualTotal,
        speedBps: calcSpeed(loaded),
        stage: loaded >= actualTotal ? '正在同步至存储节点...' : '正在上传文件数据...',
      })
    },
  })

  onProgress?.({
    percent: 100,
    loadedBytes: totalBytes,
    totalBytes,
    speedBps: calcSpeed(totalBytes),
    stage: '上传完成！',
  })
  return asset
}

export function buildDownloadUrl(publicUrl: string): string {
  if (!publicUrl) return ''
  const separator = publicUrl.includes('?') ? '&' : '?'
  return `${publicUrl}${separator}download=1`
}

export function extByMIME(mime: string): string {
  const map: Record<string, string> = {
    'image/jpeg': '.jpg',
    'image/png': '.png',
    'image/webp': '.webp',
    'image/gif': '.gif',
    'image/svg+xml': '.svg',
    'image/avif': '.avif',
    'image/heic': '.heic',
    'image/x-icon': '.ico',
    'image/vnd.microsoft.icon': '.ico',
    'video/mp4': '.mp4',
    'video/webm': '.webm',
    'video/quicktime': '.mov',
    'video/x-matroska': '.mkv',
    'audio/mpeg': '.mp3',
    'audio/ogg': '.ogg',
    'audio/wav': '.wav',
    'audio/aac': '.aac',
    'audio/flac': '.flac',
    'audio/mp4': '.m4a',
    'application/pdf': '.pdf',
    'application/vnd.openxmlformats-officedocument.wordprocessingml.document': '.docx',
    'application/msword': '.doc',
    'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet': '.xlsx',
    'application/vnd.ms-excel': '.xls',
    'application/vnd.openxmlformats-officedocument.presentationml.presentation': '.pptx',
    'application/vnd.ms-powerpoint': '.ppt',
    'text/csv': '.csv',
    'text/plain': '.txt',
    'application/zip': '.zip',
    'application/x-rar-compressed': '.rar',
    'application/x-7z-compressed': '.7z',
    'application/x-tar': '.tar',
    'application/gzip': '.gz',
    'application/json': '.json',
    'text/yaml': '.yaml',
  }
  return map[mime] || ''
}
// Helper to open media file URL in new tab injecting headers if necessary
export async function openMediaAsset(publicUrl: string) {
  const activeWorkerUrl = localStorage.getItem('active_worker_url') || ''
  
  // If there are no active worker overrides, we can open the URL directly.
  // The gateway server automatically appends signature tokens for private assets.
  if (!activeWorkerUrl) {
    window.open(publicUrl, '_blank')
    return
  }

  // Pre-open window synchronously to prevent mobile browser popup blockers
  const newWin = window.open('about:blank', '_blank')
  const token = getApiToken()
  try {
    const headers: Record<string, string> = {
      'Authorization': `Bearer ${token}`
    }
    const activeWorkerToken = localStorage.getItem('active_worker_token') || ''
    headers['X-Worker-Base-URL'] = activeWorkerUrl
    headers['X-Worker-Auth-Token'] = activeWorkerToken
    headers['X-Storage-Mode'] = 'proxy'

    const resp = await fetch(publicUrl, { headers })
    if (resp.ok) {
      const blob = await resp.blob()
      const objectURL = URL.createObjectURL(blob)
      if (newWin) {
        newWin.location.href = objectURL
      } else {
        window.location.href = objectURL
      }
    } else {
      if (newWin) newWin.location.href = publicUrl
    }
  } catch (_) {
    if (newWin) newWin.location.href = publicUrl
  }
}
