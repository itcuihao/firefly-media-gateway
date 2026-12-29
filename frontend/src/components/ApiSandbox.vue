<script setup lang="ts">
import { ref, inject, computed, onMounted, watch } from 'vue'
import { getApiBaseUrl, copyToClipboard, apiRequest, uploadMediaWithProgress } from '../api'
import FireflySelect from './FireflySelect.vue'

const showToast = inject<(msg: string, type?: 'success' | 'error') => void>('showToast', () => {})

const selectedApi = ref('health')

const apiOptions = [
  { label: 'GET /api/v1/health (健康检查)', value: 'health', icon: 'favorite' },
  { label: 'GET /api/v1/media (文件列表分页与检索)', value: 'list', icon: 'list' },
  { label: 'GET /api/v1/media/projects (已收录项目分类)', value: 'projects', icon: 'folder' },
  { label: 'GET /api/v1/media/usages (已收录用途标签)', value: 'usages', icon: 'label' },
  { label: 'GET /api/v1/media/{mediaId}/meta (媒体元数据详情)', value: 'meta', icon: 'info' },
  { label: 'POST /api/v1/media/upload (上传媒体文件)', value: 'upload', icon: 'cloud_upload' },
  { label: 'POST /api/v1/media/extract-clips (视频抽取动态 WebP)', value: 'extract_clips', icon: 'movie' },
  { label: 'POST /api/v1/media/extract-frames (视频抽取 JPEG 静帧)', value: 'extract_frames', icon: 'image' },
  { label: 'GET /api/v1/media/stats (媒体统计)', value: 'stats', icon: 'monitoring' },
  { label: 'DELETE /api/v1/media/{mediaId} (删除媒体文件)', value: 'delete', icon: 'delete' },
  { label: 'POST /api/v1/provider/worker/verify (验证 Worker 节点)', value: 'worker_verify', icon: 'cloud_sync' },
  { label: 'POST /api/v1/provider/telegram/chat-ids (获取 TG 群组)', value: 'telegram_chats', icon: 'forum' },
  { label: 'GET /s3 (S3 ListAllMyBuckets 列举桶)', value: 's3_buckets', icon: 'inventory_2' },
  { label: 'GET /s3/{bucket} (S3 ListObjects 列举对象)', value: 's3_list', icon: 'dataset' },
  { label: 'HEAD /s3/{bucket}/{key} (S3 HeadObject 对象元数据)', value: 's3_head', icon: 'info' }
]

// Parameter states
const sbLimit = ref('20')
const sbOffset = ref('0')
const sbListProject = ref('')
const sbListUsage = ref('')
const sbListSearch = ref('')
const sbMediaId = ref('')
const sbProject = ref('')
const sbUsage = ref('')
const sbToken = ref('')
const sbWorkerUrl = ref('')
const sbWorkerToken = ref('')
const sbBucket = ref('default')
const sbPrefix = ref('')
const sbS3MaxKeys = ref('')
const sbS3Key = ref('')
const sbAutoWebp = ref(true)
const sbNoResize = ref(false)
const sbExtractSource = ref('')
const sbExtractClips = ref('')
const sbExtractTimestamps = ref('')
const sbExtractPreset = ref('standard')
const sbExtractPreview = ref(true)
const sbExtractProject = ref('')
const sbExtractUsage = ref('')
const fileInputRef = ref<HTMLInputElement | null>(null)
const selectedFileName = ref('')

// Recent assets for quick autofill
const recentAssets = ref<Array<{ mediaId: string; project: string; usage: string; mimeType: string }>>([])
const loadingRecent = ref(false)

async function loadRecentAssets() {
  if (recentAssets.value.length > 0) return
  loadingRecent.value = true
  try {
    const data = await apiRequest<{ items?: any[]; assets?: any[] }>('/api/v1/media?limit=6')
    const items = data.items || data.assets || (Array.isArray(data) ? data : [])
    recentAssets.value = items.slice(0, 6).map((a: any) => ({
      mediaId: a.mediaId || a.id || '',
      project: a.project || 'default',
      usage: a.usage || 'default',
      mimeType: a.mimeType || ''
    }))
  } catch (_) {
    // Ignore error if not authorized yet
  } finally {
    loadingRecent.value = false
  }
}

watch(selectedApi, (newVal) => {
  if (newVal === 'meta' || newVal === 'delete') {
    loadRecentAssets()
  }
})

onMounted(() => {
  const activeWorkerUrl = localStorage.getItem('active_worker_url') || ''
  const activeWorkerToken = localStorage.getItem('active_worker_token') || ''
  if (activeWorkerUrl) sbWorkerUrl.value = activeWorkerUrl
  if (activeWorkerToken) sbWorkerToken.value = activeWorkerToken
})

// S3 Sandbox states & computed properties
const sandboxMode = ref<'rest' | 's3'>('rest')
const activeS3Client = ref('aws')

const s3Endpoint = computed(() => {
  const baseUrl = getApiBaseUrl() || (typeof window !== 'undefined' ? window.location.origin : 'https://firefly.haocit.com')
  const cleanBase = baseUrl.endsWith('/') ? baseUrl.slice(0, -1) : baseUrl
  return `${cleanBase}/s3`
})

const activeS3Code = computed(() => {
  const endpoint = s3Endpoint.value
  const token = '<MEDIA_GATEWAY_TOKEN>'
  
  if (activeS3Client.value === 'aws') {
    return `# 1. 配置 AWS CLI 连接凭证
aws configure --profile firefly
aws configure set s3.addressing_style path --profile firefly
# 交互提示时输入：
# AWS Access Key ID: ${token}
# AWS Secret Access Key: dummy
# Default region name: us-east-1
# Default output format: json

# 2. 列举所有存储桶 (ListBuckets)
aws --endpoint-url "${endpoint}" --profile firefly s3api list-buckets

# 3. 上传文件 (PutObject: 支持 1段、2段、3段前缀)
# 使用单次 PutObject，上传示例小文件
aws --endpoint-url "${endpoint}" --profile firefly s3api put-object --bucket default --key myproject/cover/avatar.jpg --body ./image.jpg --content-type image/jpeg

# 4. 列出桶内文件 (ListObjects)
aws --endpoint-url "${endpoint}" --profile firefly s3api list-objects-v2 --bucket default --prefix myproject/cover/ --max-keys 20

# 5. 获取对象元数据
aws --endpoint-url "${endpoint}" --profile firefly s3api head-object --bucket default --key myproject/cover/avatar.jpg

# 6. 下载对象，服务端可能返回重定向
aws --endpoint-url "${endpoint}" --profile firefly s3api get-object --bucket default --key myproject/cover/avatar.jpg ./downloaded.jpg

# 7. 删除示例对象，请先核对 Key
aws --endpoint-url "${endpoint}" --profile firefly s3api delete-object --bucket default --key myproject/cover/avatar.jpg`
  } else if (activeS3Client.value === 's3cmd') {
    const hostPort = endpoint.replace('http://', '').replace('https://', '').replace('/s3', '')
    return `# 1. 创建 s3cmd 配置文件 (~/.s3cfg)
[default]
access_key = ${token}
secret_key = dummy
host_base = ${hostPort}
host_bucket = ${hostPort}/s3/%(bucket)s
use_https = ${endpoint.startsWith('https://') ? 'True' : 'False'}
signature_v2 = False

# 2. 上传文件 (PutObject)
s3cmd put ./image.jpg s3://default/myproject/cover/avatar.jpg

# 3. 列出文件 (ListObjects)
s3cmd ls s3://default/

# 4. 删除文件 (DeleteObject: 原生路径直接删除)
s3cmd del s3://default/myproject/cover/avatar.jpg`
  } else if (activeS3Client.value === 'mc') {
    return `# 1. 配置 MinIO 客户端别名
mc alias set firefly "${s3Endpoint.value}" "${token}" dummy --api S3v4

# 2. 查看存储桶
mc ls firefly/

# 3. 上传文件
mc cp ./image.jpg firefly/default/myproject/cover/avatar.jpg

# 4. 列出桶内文件
mc ls firefly/default/

# 5. 删除文件
mc rm firefly/default/myproject/cover/avatar.jpg`
  } else if (activeS3Client.value === 'rclone') {
    return `# 1. 添加 Rclone 配置 (~/.config/rclone/rclone.conf)
[firefly]
type = s3
provider = Other
access_key_id = ${token}
secret_access_key = dummy
endpoint = ${s3Endpoint.value}
force_path_style = true

# 2. 列出存储桶
rclone lsd firefly:

# 3. 拷贝上传文件
rclone copyto ./image.jpg firefly:default/myproject/cover/avatar.jpg

# 4. 列出桶内资源
rclone ls firefly:default/

# 5. 删除文件
rclone deletefile firefly:default/myproject/cover/avatar.jpg`
  } else if (activeS3Client.value === 'node') {
    return `// Node.js 使用 AWS SDK v3 访问 Firefly S3 兼容网关
const { 
  S3Client, 
  PutObjectCommand, 
  ListObjectsV2Command,
  HeadObjectCommand
} = require("@aws-sdk/client-s3");
const fs = require("fs");

const s3 = new S3Client({
  endpoint: "${s3Endpoint.value}",
  region: "us-east-1",
  credentials: {
    accessKeyId: "${token}",
    secretAccessKey: "dummy"
  },
  forcePathStyle: true // 必须启用 path-style 访问
});

async function main() {
  // 1. 上传文件
  const stream = fs.createReadStream("./image.jpg");
  await s3.send(new PutObjectCommand({
    Bucket: "default",
    Key: "myproject/cover/avatar.jpg",
    Body: stream,
    ContentType: "image/jpeg"
  }));
  console.log("上传成功！");

  // 2. 列举文件
  const list = await s3.send(new ListObjectsV2Command({
    Bucket: "default",
    MaxKeys: 10
  }));
  console.log("文件列表:", list.Contents?.map(c => c.Key));

  // 3. 获取对象元数据
  const metadata = await s3.send(new HeadObjectCommand({
    Bucket: "default",
    Key: "myproject/cover/avatar.jpg"
  }));
  console.log("对象大小:", metadata.ContentLength);
}

main().catch(console.error);`
  }
  return ''
})

async function copyS3Command() {
  const ok = await copyToClipboard(activeS3Code.value)
  if (ok) {
    showToast('示例代码已复制到剪贴板！')
  } else {
    showToast('复制失败，请手动选择复制', 'error')
  }
}

function convertImageToWebp(file: File, quality = 0.85): Promise<Blob> {
  return new Promise((resolve, reject) => {
    if (file.type === 'image/webp') {
      resolve(file)
      return
    }

    const reader = new FileReader()
    reader.readAsDataURL(file)
    reader.onload = (event) => {
      const img = new Image()
      img.src = event.target?.result as string
      img.onload = () => {
        const canvas = document.createElement('canvas')
        canvas.width = img.naturalWidth
        canvas.height = img.naturalHeight
        
        const ctx = canvas.getContext('2d')
        if (!ctx) {
          reject(new Error('Failed to get 2D context'))
          return
        }
        ctx.drawImage(img, 0, 0)
        
        canvas.toBlob((blob) => {
          if (blob) {
            resolve(blob)
          } else {
            reject(new Error('Canvas conversion to webp blob failed'))
          }
        }, 'image/webp', quality)
      }
      img.onerror = (err) => {
        reject(err)
      }
    }
    reader.onerror = (err) => {
      reject(err)
    }
  })
}

// Output states
const statusPillVisible = ref(false)
const statusPillText = ref('')
const statusPillStyle = ref({ background: '', color: '' })
const responseBody = ref('等待发送请求，联调数据将在此实时高亮渲染...')
const apiLoading = ref(false)
const extractionImages = ref<{ url: string; label: string; recommended: boolean }[]>([])
const isExtraction = computed(() => selectedApi.value === 'extract_clips' || selectedApi.value === 'extract_frames')

const extractionRequest = computed(() => {
  const clips = selectedApi.value === 'extract_clips'
  const source = sbExtractSource.value.trim()
  const sourceField = /^(https?:\/\/|\/)/i.test(source) ? 'source_url' : 'media_id'
  const body: Record<string, unknown> = {
    [sourceField]: source || '<mediaId>',
    preview_only: sbExtractPreview.value
  }
  let error = source ? '' : '请输入已上传视频的媒体 ID 或链接'
  if (!sbExtractPreview.value) {
    if (sbExtractProject.value.trim()) body.project = sbExtractProject.value.trim()
    if (sbExtractUsage.value.trim()) body.usage = sbExtractUsage.value.trim()
  }
  if (clips) {
    const ranges = sbExtractClips.value.trim().split(/\r?\n/).filter(line => line.trim()).map(line =>
      line.trim().split(/[\s,，]+/).map(Number)
    )
    if (ranges.length > 6 || ranges.some(([start, end, ...rest]) =>
      start === undefined || end === undefined || rest.length || !Number.isFinite(start) ||
      !Number.isFinite(end) || start < 0 || end - start < 0.5 || end - start > 8
    )) error ||= '最多填写 6 个片段，每行是起止秒数，时长须为 0.5–8 秒'
    body.preset = sbExtractPreset.value
    if (ranges.length) body.clips = ranges.map(([start_sec, end_sec]) => ({ start_sec, end_sec }))
  } else if (sbExtractTimestamps.value.trim()) {
    const values = sbExtractTimestamps.value.trim().split(/[\s,，]+/).filter(Boolean).map(Number)
    if (!values.length || values.length > 12 || values.some(value => !Number.isFinite(value) || value < 0)) {
      error ||= '请填写 1–12 个非负时间点，单位为秒'
    }
    body.timestamps = values
  }
  return { path: `/api/v1/media/extract-${clips ? 'clips' : 'frames'}`, body, error }
})

const s3Request = computed(() => {
  const bucket = encodeURIComponent(sbBucket.value.trim() || 'default')
  if (selectedApi.value === 's3_head') {
    const key = (sbS3Key.value.trim() || '<key>').split('/').map(encodeURIComponent).join('/')
    return { path: `/s3/${bucket}/${key}`, method: 'HEAD' }
  }
  const params = new URLSearchParams({ 'list-type': '2' })
  if (sbPrefix.value.trim()) params.set('prefix', sbPrefix.value.trim())
  if (sbS3MaxKeys.value) params.set('max-keys', String(sbS3MaxKeys.value))
  return { path: `/s3/${bucket}?${params}`, method: 'GET' }
})

function onFileChange(e: Event) {
  const target = e.target as HTMLInputElement
  if (target.files && target.files.length > 0) {
    selectedFileName.value = target.files[0].name
  } else {
    selectedFileName.value = ''
  }
}

async function copyConsoleOutput() {
  const ok = await copyToClipboard(responseBody.value)
  if (ok) {
    showToast('已成功复制到剪贴板！')
  } else {
    showToast('复制失败，请手动选择复制', 'error')
  }
}

async function copyCurlCommand() {
  const ok = await copyToClipboard(generatedCurl.value)
  if (ok) {
    showToast('Curl 命令已复制到剪贴板！')
  } else {
    showToast('复制失败，请手动选择复制', 'error')
  }
}

// Compute curl dynamically based on the current form state
const generatedCurl = computed(() => {
  const baseUrl = getApiBaseUrl() || (typeof window !== 'undefined' ? window.location.origin : '')
  const cleanBase = baseUrl.endsWith('/') ? baseUrl.slice(0, -1) : baseUrl
  
  let path = ''
  let method = 'GET'
  let queryParams = ''
  const headers: Record<string, string> = {}
  let bodyStr = ''
  let isMultipart = false
  const multipartParts: { key: string; value: string; isFile?: boolean }[] = []

  // Auth Header
  const token = localStorage.getItem('media_gateway_token') || ''
  if (token || isExtraction.value || selectedApi.value === 'upload') {
    headers['Authorization'] = 'Bearer <MEDIA_GATEWAY_TOKEN>'
  }

  // Active Worker Overrides
  const activeWorkerUrl = localStorage.getItem('active_worker_url') || ''
  const activeWorkerToken = localStorage.getItem('active_worker_token') || ''
  if (activeWorkerUrl) {
    headers['X-Worker-Base-URL'] = activeWorkerUrl
    if (activeWorkerToken) headers['X-Worker-Auth-Token'] = '<WORKER_AUTH_TOKEN>'
    headers['X-Storage-Mode'] = 'proxy'
  }

  if (selectedApi.value === 'health') {
    path = '/api/v1/health'
    method = 'GET'
  } else if (selectedApi.value === 'list') {
    path = '/api/v1/media'
    method = 'GET'
    const params = new URLSearchParams()
    if (sbLimit.value) params.set('limit', sbLimit.value)
    if (sbOffset.value) params.set('offset', sbOffset.value)
    if (sbListProject.value.trim()) params.set('project', sbListProject.value.trim())
    if (sbListUsage.value.trim()) params.set('usage', sbListUsage.value.trim())
    if (sbListSearch.value.trim()) params.set('search', sbListSearch.value.trim())
    const q = params.toString()
    queryParams = q ? `?${q}` : ''
  } else if (selectedApi.value === 'projects') {
    path = '/api/v1/media/projects'
    method = 'GET'
  } else if (selectedApi.value === 'stats') {
    path = '/api/v1/media/stats'
  } else if (isExtraction.value) {
    path = extractionRequest.value.path
    method = 'POST'
    headers['Content-Type'] = 'application/json'
    bodyStr = JSON.stringify(extractionRequest.value.body)
  } else if (selectedApi.value === 'usages') {
    path = '/api/v1/media/usages'
    method = 'GET'
  } else if (selectedApi.value === 'meta') {
    const mediaId = sbMediaId.value.trim() || '<mediaId>'
    path = `/api/v1/media/${encodeURIComponent(mediaId)}/meta`
    method = 'GET'
  } else if (selectedApi.value === 'delete') {
    const mediaId = sbMediaId.value.trim() || '<mediaId>'
    path = `/api/v1/media/${encodeURIComponent(mediaId)}`
    method = 'DELETE'
  } else if (selectedApi.value === 'worker_verify') {
    path = '/api/v1/provider/worker/verify'
    method = 'POST'
    headers['Content-Type'] = 'application/json'
    bodyStr = JSON.stringify({
      url: sbWorkerUrl.value.trim(),
      token: sbWorkerToken.value.trim() ? '<WORKER_AUTH_TOKEN>' : ''
    })
  } else if (selectedApi.value === 'telegram_chats') {
    path = '/api/v1/provider/telegram/chat-ids'
    method = 'POST'
    headers['Content-Type'] = 'application/json'
    bodyStr = JSON.stringify({ token: sbToken.value.trim() ? '<TELEGRAM_BOT_TOKEN>' : '' })
  } else if (selectedApi.value === 'upload') {
    path = '/api/v1/media/upload'
    method = 'POST'
    isMultipart = true
    const fileName = selectedFileName.value || 'file.jpg'
    if (sbProject.value.trim()) {
      multipartParts.push({ key: 'project', value: sbProject.value.trim() })
    }
    if (sbUsage.value.trim()) {
      multipartParts.push({ key: 'usage', value: sbUsage.value.trim() })
    }
    if (sbNoResize.value) multipartParts.push({ key: 'no_resize', value: 'true' })
    multipartParts.push({ key: 'file', value: `@${fileName}`, isFile: true })
  } else if (selectedApi.value === 's3_buckets') {
    path = '/s3'
    method = 'GET'
  } else if (selectedApi.value === 's3_list' || selectedApi.value === 's3_head') {
    path = s3Request.value.path
    method = s3Request.value.method
  }

  const quote = (value: string) => "'" + value.replaceAll("'", "'\"'\"'") + "'"
  const args = [
    'curl ' + (method === 'HEAD' ? '-I' : '-X ' + method) + ' ' + quote(cleanBase + path + queryParams)
  ]
  for (const [key, value] of Object.entries(headers)) {
    args.push('-H ' + quote(key + ': ' + value))
  }
  for (const part of multipartParts) {
    args.push((part.isFile ? '-F ' : '--form-string ') + quote(part.key + '=' + part.value))
  }
  if (!isMultipart && bodyStr) args.push('-d ' + quote(bodyStr))

  return args.join(' ' + String.fromCharCode(92) + '\n  ')
})

async function runSandboxApi() {
  responseBody.value = '发送请求中，请稍后...'
  extractionImages.value = []
  statusPillVisible.value = false
  apiLoading.value = true

  const startTime = performance.now()
  let fetchUrl = ''
  let options: RequestInit = {
    method: 'GET'
  }

  try {
    const token = localStorage.getItem('media_gateway_token') || ''
    const headers: Record<string, string> = {}
    if (token) {
      headers['Authorization'] = `Bearer ${token}`
    }

    // Active worker headers override
    const activeWorkerUrl = localStorage.getItem('active_worker_url') || ''
    const activeWorkerToken = localStorage.getItem('active_worker_token') || ''
    if (activeWorkerUrl) {
      headers['X-Worker-Base-URL'] = activeWorkerUrl
      headers['X-Worker-Auth-Token'] = activeWorkerToken
      headers['X-Storage-Mode'] = 'proxy'
    }

    if (selectedApi.value === 'health') {
      fetchUrl = '/api/v1/health'
      options = { method: 'GET', headers }
    } else if (selectedApi.value === 'list') {
      const params = new URLSearchParams()
      if (sbLimit.value) params.set('limit', sbLimit.value)
      if (sbOffset.value) params.set('offset', sbOffset.value)
      if (sbListProject.value.trim()) params.set('project', sbListProject.value.trim())
      if (sbListUsage.value.trim()) params.set('usage', sbListUsage.value.trim())
      if (sbListSearch.value.trim()) params.set('search', sbListSearch.value.trim())
      fetchUrl = `/api/v1/media?${params.toString()}`
      options = { method: 'GET', headers }
    } else if (selectedApi.value === 'projects') {
      fetchUrl = '/api/v1/media/projects'
      options = { method: 'GET', headers }
    } else if (selectedApi.value === 'stats') {
      fetchUrl = '/api/v1/media/stats'
      options = { method: 'GET', headers }
    } else if (isExtraction.value) {
      const request = extractionRequest.value
      if (request.error) {
        responseBody.value = request.error
        showToast(request.error, 'error')
        return
      }
      fetchUrl = request.path
      options = {
        method: 'POST',
        headers: { ...headers, 'Content-Type': 'application/json' },
        body: JSON.stringify(request.body)
      }
    } else if (selectedApi.value === 'usages') {
      fetchUrl = '/api/v1/media/usages'
      options = { method: 'GET', headers }
    } else if (selectedApi.value === 'meta') {
      const mediaId = sbMediaId.value.trim()
      if (!mediaId) {
        showToast('请先输入 mediaId 参数！', 'error')
        responseBody.value = '错误: 缺少 mediaId'
        apiLoading.value = false
        return
      }
      fetchUrl = `/api/v1/media/${encodeURIComponent(mediaId)}/meta`
      options = { method: 'GET', headers }
    } else if (selectedApi.value === 'delete') {
      const mediaId = sbMediaId.value.trim()
      if (!mediaId) {
        showToast('请先输入 mediaId 参数！', 'error')
        responseBody.value = '错误: 缺少 mediaId'
        apiLoading.value = false
        return
      }
      fetchUrl = `/api/v1/media/${encodeURIComponent(mediaId)}`
      options = { method: 'DELETE', headers }
    } else if (selectedApi.value === 'worker_verify') {
      fetchUrl = '/api/v1/provider/worker/verify'
      options = {
        method: 'POST',
        headers: Object.assign({ 'Content-Type': 'application/json' }, headers),
        body: JSON.stringify({
          url: sbWorkerUrl.value.trim(),
          token: sbWorkerToken.value.trim()
        })
      }
    } else if (selectedApi.value === 'telegram_chats') {
      const tgToken = sbToken.value.trim()
      fetchUrl = '/api/v1/provider/telegram/chat-ids'
      options = {
        method: 'POST',
        headers: Object.assign({ 'Content-Type': 'application/json' }, headers),
        body: JSON.stringify({ token: tgToken })
      }
    } else if (selectedApi.value === 'upload') {
      const project = sbProject.value.trim()
      const usage = sbUsage.value.trim()
      const fileInput = fileInputRef.value

      if (!fileInput || !fileInput.files || !fileInput.files[0]) {
        showToast('请在参数中选择一个文件！', 'error')
        responseBody.value = '错误: 请选择文件'
        apiLoading.value = false
        return
      }

      let fileToUpload = fileInput.files[0]
      const isJpgOrPng = fileToUpload.type === 'image/jpeg' || fileToUpload.type === 'image/png'

      if (isJpgOrPng && sbAutoWebp.value && !sbNoResize.value) {
        showToast('正在本地优化压缩并转换为 WebP 格式...', 'success')
        try {
          const webpBlob = await convertImageToWebp(fileToUpload)
          let newName = fileToUpload.name
          const lastDot = newName.lastIndexOf('.')
          if (lastDot !== -1) {
            newName = newName.substring(0, lastDot) + '.webp'
          } else {
            newName = newName + '.webp'
          }
          fileToUpload = new File([webpBlob], newName, { type: 'image/webp' })
        } catch (err: any) {
          console.warn('WebP conversion failed, fallback to original:', err)
        }
      }

      statusPillVisible.value = true
      statusPillStyle.value = {
        background: 'rgba(0, 229, 255, 0.12)',
        color: '#00e5ff'
      }
      statusPillText.value = '准备上传...'

      const asset = await uploadMediaWithProgress({
        file: fileToUpload,
        project,
        usage,
        noResize: sbNoResize.value,
        onProgress: (info) => {
          const speedMB = info.speedBps > 0 ? ` • ${(info.speedBps / (1024 * 1024)).toFixed(1)} MB/s` : ''
          statusPillText.value = `${info.percent}%${speedMB}`
          responseBody.value = `// ${info.stage} (${info.percent}%)`
        }
      })

      const duration = (performance.now() - startTime).toFixed(0)
      statusPillText.value = `HTTP 201 • ${duration}ms`
      statusPillStyle.value = {
        background: 'rgba(0, 229, 255, 0.15)',
        color: '#00e5ff'
      }
      responseBody.value = JSON.stringify(asset, null, 2)
      showToast('API 请求执行成功！')
      return
    } else if (selectedApi.value === 's3_buckets') {
      fetchUrl = '/s3'
      options = { method: 'GET', headers }
    } else if (selectedApi.value === 's3_list' || selectedApi.value === 's3_head') {
      if (selectedApi.value === 's3_head' && !sbS3Key.value.trim()) {
        responseBody.value = '请输入 S3 对象键'
        showToast(responseBody.value, 'error')
        return
      }
      if (selectedApi.value === 's3_list' && sbS3MaxKeys.value !== '') {
        const limit = Number(sbS3MaxKeys.value)
        if (!Number.isInteger(limit) || limit < 1 || limit > 1000) {
          responseBody.value = 'max-keys 请输入 1–1000 的整数'
          showToast(responseBody.value, 'error')
          return
        }
      }
      fetchUrl = s3Request.value.path
      options = { method: s3Request.value.method, headers }
    }

    // Call fetch directly to get raw response and custom timing metrics
    const baseUrl = getApiBaseUrl()
    const cleanBase = baseUrl.endsWith('/') ? baseUrl.slice(0, -1) : baseUrl
    const cleanPath = fetchUrl.startsWith('/') ? fetchUrl : '/' + fetchUrl
    const targetUrl = cleanBase + cleanPath

    const response = await fetch(targetUrl, options)
    const duration = (performance.now() - startTime).toFixed(0)

    // Update status badge
    statusPillVisible.value = true
    statusPillText.value = `HTTP ${response.status} • ${duration}ms`
    
    if (response.status >= 200 && response.status < 300) {
      statusPillStyle.value = {
        background: 'rgba(0, 229, 255, 0.15)',
        color: '#00e5ff'
      }
      showToast('API 请求执行成功！')
    } else {
      statusPillStyle.value = {
        background: 'rgba(255, 180, 171, 0.15)',
        color: '#ffb4ab'
      }
      showToast(`请求失败: HTTP ${response.status}`, 'error')
    }

    if (response.status === 204) {
      responseBody.value = '// 204 No Content (操作执行成功，无返回值)'
      return
    }

    if (options.method === 'HEAD') {
      const names = ['Content-Type', 'Content-Length', 'Last-Modified', 'ETag']
      responseBody.value = names.flatMap(name => {
        const value = response.headers.get(name)
        return value === null ? [] : [`${name}: ${value}`]
      }).join('\n') || `HTTP ${response.status}`
      return
    }

    const contentType = response.headers.get('Content-Type')
    if (contentType && contentType.indexOf('application/json') !== -1) {
      const jsonVal = await response.json()
      if (fetchUrl.startsWith('/api/v1/media/extract-') && response.ok) {
        const items = jsonVal.clips ?? jsonVal.frames
        extractionImages.value = Array.isArray(items) ? items.flatMap((item: { url?: string; is_golden?: boolean }, index: number) =>
          typeof item?.url === 'string' && /^data:image\/(webp|jpeg);base64,/i.test(item.url)
            ? [{ url: item.url, label: `结果 ${index + 1}`, recommended: item.is_golden === true }]
            : []
        ) : []
      }
      const previewURLs = new Set(extractionImages.value.map(image => image.url))
      responseBody.value = JSON.stringify(jsonVal, (key, value) => {
        return key === 'url' && previewURLs.has(value) ? '[图片见下方预览]' : value
      }, 2)
    } else {
      responseBody.value = await response.text()
    }
  } catch (err: any) {
    const duration = (performance.now() - startTime).toFixed(0)
    statusPillVisible.value = true
    statusPillText.value = `ERROR • ${duration}ms`
    statusPillStyle.value = {
      background: 'rgba(255, 180, 171, 0.15)',
      color: '#ffb4ab'
    }
    responseBody.value = `请求捕获异常: ${err.message}\n检查控制台报错或服务器网络配置。`
    showToast('请求链接错误', 'error')
  } finally {
    apiLoading.value = false
  }
}

// Quick trigger S3 direct test from the S3 reference tab
async function runS3Test(target: 'buckets' | 'objects') {
  if (target === 'buckets') {
    selectedApi.value = 's3_buckets'
  } else {
    selectedApi.value = 's3_list'
    sbBucket.value = 'default'
  }
  sandboxMode.value = 'rest'
  await runSandboxApi()
}
</script>

<template>
  <div class="panel-view active" id="panel_sandbox">
    <!-- Sandbox Mode Tabs Toggle -->
    <div class="mode-tabs-bar">
      <button :class="['m3-btn', sandboxMode === 'rest' ? 'm3-btn-primary' : 'm3-btn-secondary']" @click="sandboxMode = 'rest'">
        <span class="material-symbols-rounded" style="font-size: 18px;">api</span>
        <span>REST API 接口联调</span>
      </button>
      <button :class="['m3-btn', sandboxMode === 's3' ? 'm3-btn-primary' : 'm3-btn-secondary']" @click="sandboxMode = 's3'">
        <span class="material-symbols-rounded" style="font-size: 18px;">cloud</span>
        <span>S3 兼容协议与客户端接入</span>
      </button>
    </div>

    <!-- REST API Sandbox View -->
    <div v-if="sandboxMode === 'rest'" class="api-sandbox-layout">
      <!-- Left panel: Form Controls -->
      <div class="m3-card api-params-col">
        <h2 class="section-title">
          <span class="material-symbols-rounded" style="color: #00e5ff;">network_check</span>
          API 测试参数选择
        </h2>
        <p style="font-size: 13px; color: rgba(255,255,255,0.6); margin-bottom: 20px;">
          选择 API 端点，系统将自动生成对应的 Curl 命令并支持在线真实发起调用。
        </p>
        
        <div class="form-field">
          <label>选择调试 API</label>
          <FireflySelect v-model="selectedApi" :options="apiOptions" min-width="100%" />
        </div>

        <!-- Dynamic parameters builder container -->
        <div id="sandboxParamsContainer" style="margin-top: 20px;">
          <!-- GET /api/v1/media list parameters -->
          <div v-if="selectedApi === 'list'">
            <div style="display: grid; grid-template-columns: 1fr 1fr; gap: 12px;">
              <div class="form-field">
                <label>每页条数 (limit)</label>
                <div class="input-wrapper">
                  <input v-model="sbLimit" type="number" placeholder="默认 20" />
                </div>
              </div>
              <div class="form-field">
                <label>偏移起始 (offset)</label>
                <div class="input-wrapper">
                  <input v-model="sbOffset" type="number" placeholder="默认 0" />
                </div>
              </div>
            </div>
            <div style="display: grid; grid-template-columns: 1fr 1fr; gap: 12px;">
              <div class="form-field">
                <label>过滤项目 (project)</label>
                <div class="input-wrapper">
                  <input v-model="sbListProject" type="text" placeholder="可选，如 sheep" />
                </div>
              </div>
              <div class="form-field">
                <label>过滤用途 (usage)</label>
                <div class="input-wrapper">
                  <input v-model="sbListUsage" type="text" placeholder="可选，如 cover" />
                </div>
              </div>
            </div>
            <div class="form-field">
              <label>关键词搜索 (search)</label>
              <div class="input-wrapper">
                <input v-model="sbListSearch" type="text" placeholder="ID 或标签前缀" />
              </div>
            </div>
          </div>

          <!-- GET /meta or DELETE assets parameters -->
          <div v-else-if="selectedApi === 'meta' || selectedApi === 'delete'">
            <div class="form-field">
              <label>媒体 ID (mediaId)</label>
              <div class="input-wrapper">
                <input v-model="sbMediaId" type="text" placeholder="32 位十六进制媒体 UUID" />
              </div>
            </div>

            <!-- Quick autofill chips -->
            <div style="margin-top: 12px;">
              <div style="font-size: 11px; color: rgba(255,255,255,0.5); margin-bottom: 6px; display: flex; align-items: center; justify-content: space-between;">
                <span>从最近收录媒体快速填入 ID:</span>
                <span v-if="loadingRecent" style="color: #00e5ff; font-size: 11px;">加载中...</span>
              </div>
              <div class="quick-id-chips">
                <button
                  v-for="item in recentAssets"
                  :key="item.mediaId"
                  type="button"
                  class="id-chip-btn"
                  :class="{ active: sbMediaId === item.mediaId }"
                  @click="sbMediaId = item.mediaId"
                  :title="`${item.project}/${item.usage} (${item.mimeType})`"
                >
                  <span class="chip-dot"></span>
                  <span class="chip-id">{{ item.mediaId.slice(0, 8) }}...</span>
                  <span class="chip-tag">{{ item.project }}</span>
                </button>
                <span v-if="!loadingRecent && recentAssets.length === 0" style="font-size: 12px; color: rgba(255,255,255,0.4);">
                  暂无活跃媒体或尚未登录
                </span>
              </div>
            </div>
          </div>

          <!-- POST /media/upload parameters -->
          <div v-else-if="selectedApi === 'upload'">
            <div class="form-field">
              <label>所属项目 (project: 选填)</label>
              <div class="input-wrapper">
                <input v-model="sbProject" type="text" placeholder="选填，留空默认归入 default" />
              </div>
            </div>
            <div class="form-field">
              <label>使用用途 (usage: 选填，支持 cover/scene/avatar/audio/file)</label>
              <div class="input-wrapper">
                <input v-model="sbUsage" type="text" placeholder="选填，留空将根据 MIME 类型自动推导" />
              </div>
            </div>
            <div class="form-field">
              <label style="display: flex; align-items: center; gap: 8px; cursor: pointer; user-select: none; color: rgba(255,255,255,0.8);">
                <input type="checkbox" v-model="sbAutoWebp" :disabled="sbNoResize" style="accent-color: #00e5ff;" />
                <span>自动优化图片并转换为 WebP 格式</span>
              </label>
            </div>
            <div class="form-field">
              <label class="sandbox-check">
                <input type="checkbox" v-model="sbNoResize" />
                <span>保留原图，跳过封面缩放（no_resize）</span>
              </label>
            </div>
            <div class="form-field">
              <label>选择媒体文件 (file)</label>
              <div class="input-wrapper">
                <input ref="fileInputRef" type="file" accept="image/*,video/*,audio/*,.pdf,.zip" @change="onFileChange" />
              </div>
            </div>
          </div>

          <div v-else-if="isExtraction">
            <div class="form-field">
              <label for="extract-source">视频来源</label>
              <div class="input-wrapper">
                <input id="extract-source" v-model="sbExtractSource" placeholder="媒体 ID 或本图床的视频链接" />
              </div>
            </div>
            <template v-if="selectedApi === 'extract_clips'">
              <div class="form-field">
                <label for="extract-preset">WebP 预设（preset）</label>
                <select id="extract-preset" v-model="sbExtractPreset" class="sandbox-param">
                  <option value="lite">轻量（lite）</option>
                  <option value="standard">标准（standard）</option>
                  <option value="hd">高清（hd）</option>
                </select>
              </div>
              <div class="form-field">
                <label for="extract-clips">片段起止时间（秒）</label>
                <textarea id="extract-clips" v-model="sbExtractClips" class="sandbox-param" rows="3"
                  placeholder="每行一段，例如 0,2。留空由服务端选择。" />
              </div>
            </template>
            <div v-else class="form-field">
              <label for="extract-frames">抽帧时间点（秒，选填，最多 12 个）</label>
              <div class="input-wrapper">
                <input id="extract-frames" v-model="sbExtractTimestamps" placeholder="例如 0, 1.5, 3" />
              </div>
              <small>留空时自动抽取 5 帧，并标记推荐封面。</small>
            </div>
            <div class="form-field">
              <label class="sandbox-check">
                <input type="checkbox" v-model="sbExtractPreview" />
                <span>仅预览（取消后会保存新媒体）</span>
              </label>
            </div>
            <template v-if="!sbExtractPreview">
              <div class="form-field">
                <label for="extract-project">保存项目（选填）</label>
                <div class="input-wrapper">
                  <input id="extract-project" v-model="sbExtractProject" placeholder="留空沿用源项目" />
                </div>
              </div>
              <div class="form-field">
                <label for="extract-usage">保存用途（选填）</label>
                <div class="input-wrapper">
                  <input id="extract-usage" v-model="sbExtractUsage" placeholder="留空使用服务端默认值" />
                </div>
              </div>
            </template>
          </div>

          <!-- POST /provider/worker/verify parameter -->
          <div v-else-if="selectedApi === 'worker_verify'">
            <div class="form-field">
              <label>Worker 节点地址 (url)</label>
              <div class="input-wrapper">
                <input v-model="sbWorkerUrl" type="text" placeholder="https://xxx.workers.dev" />
              </div>
            </div>
            <div class="form-field">
              <label>Worker 访问密钥 (token)</label>
              <div class="input-wrapper">
                <input v-model="sbWorkerToken" type="password" placeholder="CF Worker 环境变量配置的 Token" />
              </div>
            </div>
          </div>

          <!-- POST /provider/telegram/chat-ids parameter -->
          <div v-else-if="selectedApi === 'telegram_chats'">
            <div class="form-field">
              <label>Telegram Bot Token</label>
              <div class="input-wrapper">
                <input v-model="sbToken" type="password" placeholder="留空则使用网关环境变量默认配置" />
              </div>
            </div>
          </div>

          <!-- GET /s3/list parameter -->
          <div v-else-if="selectedApi === 's3_list' || selectedApi === 's3_head'">
            <div class="form-field">
              <label>存储桶名称 (bucket)</label>
              <div class="input-wrapper">
                <input v-model="sbBucket" type="text" placeholder="例如 default 或 media-assets" />
              </div>
            </div>
            <div v-if="selectedApi === 's3_list'" class="form-field">
              <label for="s3-max-keys">返回条数上限（max-keys）</label>
              <div class="input-wrapper">
                <input id="s3-max-keys" v-model="sbS3MaxKeys" type="number" min="1" max="1000" placeholder="默认 1000" />
              </div>
            </div>
            <div v-else class="form-field">
              <label for="s3-key">对象键（key）</label>
              <div class="input-wrapper">
                <input id="s3-key" v-model="sbS3Key" placeholder="使用列举结果返回的 Key" />
              </div>
            </div>
            <div v-if="selectedApi === 's3_list'" class="form-field">
              <label>对象前缀 (prefix)</label>
              <div class="input-wrapper">
                <input v-model="sbPrefix" type="text" placeholder="例如 sheep/ 或 sheep/cover/" />
              </div>
            </div>
          </div>

          <!-- No parameters needed -->
          <p v-else style="font-size: 13px; color: rgba(255,255,255,0.5);">此接口无需配置额外参数，点击下方按钮直接发起请求。</p>
        </div>

        <div style="margin-top: 28px;">
          <button class="m3-btn m3-btn-primary" style="width: 100%;" @click="runSandboxApi" :disabled="apiLoading">
            <span class="material-symbols-rounded">play_arrow</span>
            <span>{{ apiLoading ? '请求中...' : '发起 API 请求' }}</span>
          </button>
        </div>
      </div>

      <!-- Right panel: Code Output console -->
      <div class="api-response-col">
        <!-- Request Curl Block -->
        <div class="console-header" style="margin-bottom: 8px;">
          <h2 class="section-title" style="margin-bottom: 0;">
            <span class="material-symbols-rounded" style="color: #00e5ff;">code</span>
            请求 Curl 命令
          </h2>
          <button class="m3-btn m3-btn-secondary m3-btn-sm" @click="copyCurlCommand">
            <span class="material-symbols-rounded" style="font-size: 16px;">content_copy</span>
            <span>复制 Curl</span>
          </button>
        </div>
        <div class="console-output font-mono" style="min-height: auto; max-height: 180px; margin-bottom: 24px; color: #a5d6ff; background: #06090d; overflow-y: auto; border: 1px solid rgba(255,255,255,0.06); padding: 14px; border-radius: 8px;">{{ generatedCurl }}</div>

        <!-- Response Console -->
        <div class="console-header">
          <h2 class="section-title" style="margin-bottom: 0;">
            <span class="material-symbols-rounded" style="color: #fbbf24;">terminal</span>
            联调响应控制台
          </h2>
          
          <div style="display: flex; gap: 10px; align-items: center;">
            <div class="status-pill" id="sandboxStatusPill" v-if="statusPillVisible" :style="statusPillStyle">
              {{ statusPillText }}
            </div>
            <button class="m3-btn m3-btn-secondary m3-btn-sm" @click="copyConsoleOutput">
              <span class="material-symbols-rounded" style="font-size: 16px;">content_copy</span>
              <span>复制响应</span>
            </button>
          </div>
        </div>

        <div class="console-output font-mono" id="sandboxOutput" style="background: #06090d; border: 1px solid rgba(255,255,255,0.06); border-radius: 8px; padding: 16px; min-height: 280px; max-height: 480px; overflow-y: auto; color: #7ee787;">{{ responseBody }}</div>
        <div v-if="extractionImages.length" class="extraction-previews">
          <figure v-for="(image, index) in extractionImages" :key="index">
            <img :src="image.url" :alt="image.label" />
            <figcaption v-if="image.recommended">推荐封面</figcaption>
          </figure>
        </div>
      </div>
    </div>

    <!-- S3 Reference Panel Layout -->
    <div v-else class="s3-reference-layout">
      <!-- Overview & Live Test Card -->
      <div class="m3-card" style="margin-bottom: 24px; padding: 24px; background: rgba(255,255,255,0.02); border: 1px solid rgba(255,255,255,0.06);">
        <div style="display: flex; justify-content: space-between; align-items: flex-start; flex-wrap: wrap; gap: 16px;">
          <div>
            <h2 class="section-title" style="margin-bottom: 8px; color: #00e5ff; display: flex; align-items: center; gap: 8px;">
              <span class="material-symbols-rounded">cloud_sync</span>
              S3 兼容存储网关参考
            </h2>
            <p style="font-size: 13.5px; color: rgba(255,255,255,0.65); line-height: 1.6; max-width: 820px;">
              使用 Path-Style 访问 <code>{{ s3Endpoint }}</code>。网关支持列举、单次 PUT 上传、HEAD 元数据、GET 下载和 DELETE 对象。
            </p>
          </div>
          
          <!-- Live S3 Test Action Buttons -->
          <div style="display: flex; gap: 10px; flex-wrap: wrap;">
            <button class="m3-btn m3-btn-secondary m3-btn-sm" @click="runS3Test('buckets')">
              <span class="material-symbols-rounded" style="font-size: 16px; color: #00e5ff;">play_circle</span>
              <span>测试 ListBuckets (GET /s3)</span>
            </button>
            <button class="m3-btn m3-btn-secondary m3-btn-sm" @click="runS3Test('objects')">
              <span class="material-symbols-rounded" style="font-size: 16px; color: #fbbf24;">play_circle</span>
              <span>测试 ListObjects (GET /s3/default)</span>
            </button>
          </div>
        </div>
        
        <!-- Configuration Info Table -->
        <div class="s3-config-grid">
          <div class="s3-config-card">
            <div class="s3-config-label">服务终结点 (Endpoint)</div>
            <div class="s3-config-value font-mono">{{ s3Endpoint }}</div>
          </div>
          <div class="s3-config-card">
            <div class="s3-config-label">访问密钥 (Access Key)</div>
            <div class="s3-config-value font-mono">&lt;MEDIA_GATEWAY_TOKEN&gt;</div>
          </div>
          <div class="s3-config-card">
            <div class="s3-config-label">安全密钥 (Secret Key)</div>
            <div class="s3-config-value font-mono">dummy (任意非空字符串)</div>
          </div>
          <div class="s3-config-card">
            <div class="s3-config-label">对象键名结构 (Key Format)</div>
            <div class="s3-config-value font-mono">{project}/{usage}/{filename}</div>
          </div>
        </div>
        
        <!-- Highlight info notice -->
        <div class="m3-alert" style="background: rgba(0, 229, 255, 0.05); border: 1px solid rgba(0, 229, 255, 0.2); border-radius: 8px; padding: 14px 18px; margin-top: 20px; display: flex; gap: 12px; align-items: flex-start;">
          <span class="material-symbols-rounded" style="color: #00e5ff; font-size: 20px; flex-shrink: 0; margin-top: 1px;">verified</span>
          <div style="font-size: 13px; color: rgba(255,255,255,0.75); line-height: 1.6;">
            • 上传可使用 <code>{project}/{usage}/{filename}</code>。下载、查询或删除已有对象时，优先使用 ListObjects 返回的 Key。<br />
            • 下载可能返回 <code>307</code> 重定向。桶名是兼容入口，网关目前通过项目和用途前缀筛选对象。<br />
            • 请使用单次 PutObject。新版视频抽片、抽帧和上传时的 <code>no_resize</code> 选项通过 REST API 调用。<br />
            • SDK 的 Access Key 填写网关令牌。网关识别签名请求里的 Access Key，签名校验和 AWS 的完整权限模型尚未实现。
            <br />• 含私有媒体的部署应限制 S3 入口的访问范围。S3 读取未应用 REST 的私有媒体规则。
          </div>
        </div>
      </div>

      <!-- Client Tabs & Code Snippet Display -->
      <div class="m3-card" style="padding: 24px; background: rgba(255,255,255,0.02); border: 1px solid rgba(255,255,255,0.06);">
        <div class="s3-tabs-header">
          <div class="s3-tabs">
            <button :class="['s3-tab-btn', { active: activeS3Client === 'aws' }]" @click="activeS3Client = 'aws'">
              AWS CLI
            </button>
            <button :class="['s3-tab-btn', { active: activeS3Client === 's3cmd' }]" @click="activeS3Client = 's3cmd'">
              s3cmd
            </button>
            <button :class="['s3-tab-btn', { active: activeS3Client === 'mc' }]" @click="activeS3Client = 'mc'">
              MinIO Client (mc)
            </button>
            <button :class="['s3-tab-btn', { active: activeS3Client === 'rclone' }]" @click="activeS3Client = 'rclone'">
              Rclone
            </button>
            <button :class="['s3-tab-btn', { active: activeS3Client === 'node' }]" @click="activeS3Client = 'node'">
              Node.js (AWS SDK v3)
            </button>
          </div>
          <button class="m3-btn m3-btn-secondary m3-btn-sm" @click="copyS3Command">
            <span class="material-symbols-rounded" style="font-size: 16px;">content_copy</span>
            <span>复制示例代码</span>
          </button>
        </div>

        <div class="console-output font-mono" style="margin-top: 16px; color: #a5d6ff; background: #06090d; min-height: 260px; max-height: 420px; overflow-y: auto; white-space: pre-wrap; font-size: 13px; line-height: 1.6; border: 1px solid rgba(255,255,255,0.06); padding: 16px; border-radius: 8px;">{{ activeS3Code }}</div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sandbox-check {
  display: flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
}

.sandbox-param {
  width: 100%;
  padding: 10px 12px;
  border: 1px solid rgba(255, 255, 255, 0.16);
  border-radius: 8px;
  background: #10151d;
  color: inherit;
  font: inherit;
}

.extraction-previews {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-top: 16px;
}

.extraction-previews figure {
  margin: 0;
  text-align: center;
}

.extraction-previews img {
  max-width: min(100%, 240px);
  max-height: 240px;
  object-fit: contain;
}

.mode-tabs-bar {
  display: flex;
  gap: 10px;
  margin-bottom: 24px;
  border-bottom: 1px solid rgba(255, 255, 255, 0.08);
  padding-bottom: 14px;
}

.s3-config-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
  gap: 12px;
  margin-top: 18px;
}

.s3-config-card {
  background: rgba(255, 255, 255, 0.03);
  border: 1px solid rgba(255, 255, 255, 0.06);
  border-radius: 8px;
  padding: 12px 16px;
}

.s3-config-label {
  font-size: 11px;
  color: rgba(255, 255, 255, 0.5);
  text-transform: uppercase;
  letter-spacing: 0.5px;
  margin-bottom: 4px;
}

.s3-config-value {
  font-size: 13px;
  color: #fff;
  word-break: break-all;
}

.font-mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", "Courier New", monospace;
}

.s3-tabs-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  border-bottom: 1px solid rgba(255, 255, 255, 0.08);
  padding-bottom: 10px;
}

.s3-tabs {
  display: flex;
  gap: 6px;
}

.s3-tab-btn {
  background: transparent;
  border: none;
  color: rgba(255, 255, 255, 0.6);
  font-size: 13px;
  padding: 7px 14px;
  border-radius: 6px;
  cursor: pointer;
  transition: all 0.2s cubic-bezier(0.4, 0, 0.2, 1);
}

.s3-tab-btn:hover {
  background: rgba(255, 255, 255, 0.06);
  color: #fff;
}

.s3-tab-btn.active {
  background: rgba(0, 229, 255, 0.12);
  color: #00e5ff;
  font-weight: 600;
  border: 1px solid rgba(0, 229, 255, 0.25);
}

.quick-id-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.id-chip-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  background: rgba(255, 255, 255, 0.04);
  border: 1px solid rgba(255, 255, 255, 0.08);
  padding: 4px 10px;
  border-radius: 6px;
  cursor: pointer;
  font-size: 12px;
  color: rgba(255, 255, 255, 0.8);
  font-family: monospace;
  transition: all 0.2s ease;
}

.id-chip-btn:hover {
  background: rgba(0, 229, 255, 0.08);
  border-color: rgba(0, 229, 255, 0.3);
  color: #00e5ff;
}

.id-chip-btn.active {
  background: rgba(0, 229, 255, 0.15);
  border-color: #00e5ff;
  color: #00e5ff;
}

.chip-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #00e5ff;
  box-shadow: 0 0 6px #00e5ff;
}

.chip-tag {
  font-size: 10px;
  padding: 1px 4px;
  border-radius: 3px;
  background: rgba(255, 255, 255, 0.08);
  color: rgba(255, 255, 255, 0.6);
}

@media (max-width: 640px) {
  .s3-tabs-header {
    flex-direction: column;
    align-items: stretch;
    gap: 12px;
  }
  .s3-tabs {
    overflow-x: auto;
    white-space: nowrap;
    -webkit-overflow-scrolling: touch;
    padding-bottom: 4px;
  }
  .s3-tab-btn {
    flex-shrink: 0;
  }
}
</style>
