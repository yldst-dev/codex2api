import { RefreshCwIcon, SearchIcon, TriangleAlertIcon } from "lucide-react"
import { useCallback, useEffect, useMemo, useState } from "react"

import { CopyButton } from "@/components/copy-button"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Separator } from "@/components/ui/separator"
import { Skeleton } from "@/components/ui/skeleton"
import { Switch } from "@/components/ui/switch"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { api, errorMessage, type Account, type LiveModel, type LiveModelsState } from "@/lib/api"
import { formatDate } from "@/lib/format"

type ModelsPanelProps = {
  account: Account | null
}

const voiceRows = [
  {
    name: "파일 음성 인식",
    model: "gpt-4o-mini-transcribe",
    endpoint: "POST /v1/audio/transcriptions",
    note: "WAV, MP3, M4A, FLAC, OGG, WebM 업로드 변환",
  },
  {
    name: "실시간 스트리밍 STT",
    model: "gpt-4o-mini-transcribe",
    endpoint: "GET /v1/realtime?intent=transcription",
    note: "WebSocket으로 오디오를 보내며 실시간 받아쓰기",
  },
  {
    name: "실시간 양방향 음성",
    model: "gpt-live-1.1-codex",
    endpoint: "POST /v1/live",
    note: "WebRTC 통화 생성 후 GET /v1/live/{call_id} 사이드밴드 연결",
  },
]

function formatModalities(modalities?: string[]): string {
  if (!modalities || modalities.length === 0) return "텍스트"
  const labels = modalities.map((item) => {
    if (item === "text") return "텍스트"
    if (item === "image") return "이미지"
    if (item === "audio") return "음성"
    return item
  })
  return labels.join(", ")
}

function formatReasoning(model: LiveModel): string {
  const parts: string[] = []
  if (model.reasoning_levels && model.reasoning_levels.length > 0) {
    parts.push(model.reasoning_levels.join(", "))
  } else if (model.default_effort) {
    parts.push(model.default_effort)
  }
  if (model.fast_supported) {
    parts.push("fast 지원")
  }
  return parts.length > 0 ? parts.join(" / ") : "-"
}

function formatContextWindow(value?: number): string {
  if (!value || value <= 0) return "-"
  return value.toLocaleString("ko-KR")
}

export function ModelsPanel({ account }: ModelsPanelProps) {
  const [state, setState] = useState<LiveModelsState | null>(null)
  const [loading, setLoading] = useState(false)
  const [fetchError, setFetchError] = useState<string | null>(null)
  const [query, setQuery] = useState("")
  const [showHidden, setShowHidden] = useState(false)
  const [reloadTick, setReloadTick] = useState(0)

  const accountReady = account !== null && account.status === "active"

  const refreshModels = useCallback(() => {
    setLoading(true)
    setFetchError(null)
    setReloadTick((n) => n + 1)
  }, [])

  useEffect(() => {
    if (!accountReady) return
    let cancelled = false
    api
      .models()
      .then((next) => {
        if (cancelled) return
        setState(next)
        setFetchError(null)
      })
      .catch((err) => {
        if (cancelled) return
        setFetchError(errorMessage(err))
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [accountReady, reloadTick])

  const activeState = accountReady ? state : null
  const activeError = accountReady ? fetchError : null
  const allModels = useMemo(() => activeState?.models ?? [], [activeState])
  const hiddenCount = useMemo(
    () => allModels.filter((item) => item.visibility === "hide").length,
    [allModels],
  )
  const visibleModels = useMemo(() => {
    const keyword = query.trim().toLowerCase()
    return allModels.filter((item) => {
      if (!showHidden && item.visibility === "hide") return false
      if (!keyword) return true
      return (
        item.id.toLowerCase().includes(keyword) ||
        (item.display_name ?? "").toLowerCase().includes(keyword) ||
        (item.description ?? "").toLowerCase().includes(keyword)
      )
    })
  }, [allModels, query, showHidden])

  return (
    <Card>
      <CardHeader>
        <CardTitle>실시간 모델 목록</CardTitle>
        <CardDescription>
          현재 연결된 Codex 계정이 업스트림에서 바로 사용할 수 있는 모델을 실시간으로 조회합니다.
        </CardDescription>
        <CardAction>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={loading || !accountReady}
            onClick={refreshModels}
          >
            <RefreshCwIcon className={loading ? "animate-spin" : undefined} />
            새로고침
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent className="flex flex-col gap-5">
        {!accountReady ? (
          <Alert>
            <TriangleAlertIcon />
            <AlertTitle>Codex 계정이 연결되지 않았습니다</AlertTitle>
            <AlertDescription>
              Codex 계정 탭에서 먼저 로그인하면 현재 계정에서 사용할 수 있는 실시간 모델 목록을 불러옵니다.
            </AlertDescription>
          </Alert>
        ) : (
          <>
            {activeError && (
              <Alert variant="destructive">
                <TriangleAlertIcon />
                <AlertTitle>모델 목록을 불러오지 못했습니다</AlertTitle>
                <AlertDescription>{activeError}</AlertDescription>
              </Alert>
            )}
            {activeState && !activeState.connected && activeState.error && (
              <Alert variant="destructive">
                <TriangleAlertIcon />
                <AlertTitle>실시간 조회를 완료하지 못했습니다</AlertTitle>
                <AlertDescription>{activeState.error}</AlertDescription>
              </Alert>
            )}

            <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="relative flex-1">
                <SearchIcon className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-muted-foreground" />
                <Input
                  aria-label="모델 검색"
                  placeholder="모델 ID 또는 설명 검색"
                  className="pl-9"
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                />
              </div>
              {hiddenCount > 0 && (
                <label className="flex items-center gap-2 text-xs text-muted-foreground">
                  <Switch checked={showHidden} onCheckedChange={setShowHidden} />
                  <span>숨김 모델 {hiddenCount}개 포함</span>
                </label>
              )}
            </div>

            {activeState && activeState.connected && (
              <p className="text-xs text-muted-foreground">
                총 {visibleModels.length}개 표시됨, Codex 클라이언트 버전 {activeState.client_version}, 마지막 조회 {formatDate(activeState.fetched_at)}
              </p>
            )}

            {!activeState && !activeError ? (
              <div className="flex flex-col gap-2">
                <Skeleton className="h-10 w-full" />
                <Skeleton className="h-10 w-full" />
                <Skeleton className="h-10 w-full" />
              </div>
            ) : visibleModels.length > 0 ? (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>모델 ID</TableHead>
                    <TableHead>입력 지원</TableHead>
                    <TableHead>추론 단계 / 속도</TableHead>
                    <TableHead className="text-right">컨텍스트</TableHead>
                    <TableHead className="w-20 text-right">복사</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {visibleModels.map((model) => (
                    <TableRow key={model.id}>
                      <TableCell className="whitespace-normal">
                        <div className="flex flex-col gap-0.5">
                          <span className="font-medium break-all text-foreground">{model.id}</span>
                          {model.description && (
                            <span className="text-xs text-muted-foreground">
                              {model.description}
                            </span>
                          )}
                        </div>
                      </TableCell>
                      <TableCell className="whitespace-normal text-xs text-muted-foreground">
                        {formatModalities(model.input_modalities)}
                      </TableCell>
                      <TableCell className="whitespace-normal text-xs text-muted-foreground">
                        {formatReasoning(model)}
                      </TableCell>
                      <TableCell className="text-right text-xs text-muted-foreground">
                        {formatContextWindow(model.context_window)}
                      </TableCell>
                      <TableCell className="text-right">
                        <CopyButton value={model.id} label="복사" />
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            ) : (
              activeState?.connected && (
                <p className="text-sm text-muted-foreground">
                  조건에 맞는 모델이 없습니다.
                </p>
              )
            )}
          </>
        )}

        <Separator />

        <div className="flex flex-col gap-3">
          <div className="flex flex-col gap-1">
            <h3 className="text-sm font-semibold text-foreground">음성 및 STT 연동 모델</h3>
            <p className="text-xs text-muted-foreground">
              아래 모델은 업스트림 텍스트 모델 목록과 별도로 게이트웨이 음성 전용 경로에서 사용할 수 있습니다.
            </p>
          </div>
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>기능</TableHead>
                <TableHead>모델</TableHead>
                <TableHead>경로</TableHead>
                <TableHead className="w-20 text-right">복사</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {voiceRows.map((row) => (
                <TableRow key={row.endpoint}>
                  <TableCell className="whitespace-normal">
                    <div className="flex flex-col gap-0.5">
                      <span className="font-medium text-foreground">{row.name}</span>
                      <span className="text-xs text-muted-foreground">{row.note}</span>
                    </div>
                  </TableCell>
                  <TableCell className="whitespace-normal break-all text-xs text-foreground">{row.model}</TableCell>
                  <TableCell className="whitespace-normal break-all text-xs text-muted-foreground">{row.endpoint}</TableCell>
                  <TableCell className="text-right">
                    <CopyButton value={row.model} label="복사" />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      </CardContent>
    </Card>
  )
}
