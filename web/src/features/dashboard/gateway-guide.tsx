import { useRef, useState } from "react"

import { CopyButton } from "@/components/copy-button"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"

type GuideTab = "responses" | "models" | "vision" | "stt" | "realtime" | "sdk"

type GuideItem = {
  id: GuideTab
  label: string
  endpoint: string
  summary: string
  snippet: string
  extra?: string
}

const nestedTrigger = "flex-none group-data-vertical/tabs:w-auto group-data-vertical/tabs:justify-center"

export function GatewayGuide({ baseURL }: { baseURL: string }) {
  const [active, setActive] = useState<GuideTab>("responses")
  const promptRef = useRef<HTMLParagraphElement>(null)
  const originURL = baseURL.replace(/\/v1$/, "")
  const wsBaseURL = baseURL.replace(/^http/, "ws")
  const llmOneLineGuide =
    `이 Codex Gateway(${baseURL})를 사용해 연동해줘. ` +
    `모든 요청은 Authorization: Bearer <API_KEY> 헤더만 사용하고 쿼리 키는 쓰지 마. ` +
    `모델 목록은 GET ${baseURL}/models 에서 동적으로 조회해. ` +
    `텍스트와 이미지 응답은 POST ${baseURL}/responses 로 보내며 input은 배열, store는 false, stream은 true가 필수이고 빠른 응답이 필요할 때만 service_tier를 priority로 넣어. ` +
    `파일 음성 인식(STT)은 POST ${baseURL}/audio/transcriptions 에 multipart file과 language를 보내고 response_format은 json 또는 text를 지원해. ` +
    `실시간 스트리밍 STT는 ${wsBaseURL}/realtime?intent=transcription WebSocket에 24000Hz PCM과 model=gpt-4o-mini-transcribe로 연결해. ` +
    `실시간 양방향 음성은 POST ${baseURL}/live (model=gpt-live-1.1-codex)로 WebRTC 통화를 만들고 응답 Location 헤더의 call_id로 ${wsBaseURL}/live/{call_id} 사이드밴드 WebSocket을 연결해.`

  const guides: GuideItem[] = [
    {
      id: "responses",
      label: "응답 생성",
      endpoint: `POST ${baseURL}/responses`,
      summary:
        "기본 텍스트 대화 요청입니다. input은 배열이어야 하고 store는 false, stream은 true로 보냅니다. 빠른 속도가 필요하면 service_tier에 priority를 넣으세요.",
      snippet: `curl -N ${baseURL}/responses \\
  -H "Authorization: Bearer cg_발급받은키" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "모델_ID",
    "store": false,
    "stream": true,
    "reasoning": {"effort": "low"},
    "input": [
      {"role": "user", "content": "안녕"}
    ]
  }'`,
      extra: "모델_ID는 모델 탭에서 복사해 넣으세요. 압축 요청은 POST /v1/responses/compact 경로를 씁니다.",
    },
    {
      id: "models",
      label: "모델 조회",
      endpoint: `GET ${baseURL}/models`,
      summary:
        "현재 Codex 계정이 사용할 수 있는 모델 목록을 OpenAI 형식으로 가져옵니다. 상태 확인(/health)은 API 키 없이 호출할 수 있습니다.",
      snippet: `curl ${baseURL}/models \\
  -H "Authorization: Bearer cg_발급받은키"

curl ${originURL}/health`,
      extra: "표시 이름과 추론 단계 같은 원본 속성이 모두 필요하면 /v1 없이 /models 경로로 요청하세요.",
    },
    {
      id: "vision",
      label: "이미지 입력",
      endpoint: `POST ${baseURL}/responses`,
      summary:
        "input_image에 base64 data URL이나 공개 이미지 URL을 넣어 이미지를 함께 보냅니다. Chat Completions 형식의 image_url도 자동 변환됩니다.",
      snippet: `IMG=$(base64 < photo.png | tr -d '\\n')
curl -N ${baseURL}/responses \\
  -H "Authorization: Bearer cg_발급받은키" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "모델_ID",
    "store": false,
    "stream": true,
    "input": [{
      "role": "user",
      "content": [
        {"type": "input_text", "text": "이 사진에 무엇이 있나요?"},
        {"type": "input_image", "image_url": "data:image/png;base64,'"$IMG"'", "detail": "low"}
      ]
    }]
  }'`,
      extra: "detail을 low로 두면 입력 토큰을 절반 가까이 줄일 수 있습니다. 요청 본문 상한은 32MB입니다.",
    },
    {
      id: "stt",
      label: "파일 STT",
      endpoint: `POST ${baseURL}/audio/transcriptions`,
      summary:
        "음성 파일을 올려 텍스트로 변환합니다. WAV, MP3, M4A, FLAC, OGG, WebM 형식을 최대 32MB까지 받으며 response_format은 json, text, verbose_json을 지원합니다.",
      snippet: `curl ${baseURL}/audio/transcriptions \\
  -H "Authorization: Bearer cg_발급받은키" \\
  -F "file=@voice.wav" \\
  -F "model=gpt-4o-mini-transcribe" \\
  -F "language=ko"`,
      extra: "순수 텍스트만 바로 받으려면 -F \"response_format=text\"를 추가하세요.",
    },
    {
      id: "realtime",
      label: "실시간 음성",
      endpoint: `WS ${wsBaseURL}/realtime?intent=transcription / POST ${baseURL}/live`,
      summary:
        "실시간 받아쓰기는 WebSocket으로 24kHz PCM 오디오를 스트리밍합니다. 실시간 양방향 음성 대화는 POST /v1/live로 WebRTC 통화를 만든 뒤 Location 헤더의 call_id로 사이드밴드 WebSocket을 연결합니다.",
      snippet: `# 1) 실시간 스트리밍 STT (WebSocket 연결 후 첫 메시지)
# URL: ${wsBaseURL}/realtime?intent=transcription
# Header: Authorization: Bearer cg_발급받은키
{
  "type": "session.update",
  "session": {
    "type": "transcription",
    "audio": {
      "input": {
        "format": {"type": "audio/pcm", "rate": 24000},
        "transcription": {"model": "gpt-4o-mini-transcribe", "language": "ko"},
        "turn_detection": {"type": "server_vad", "silence_duration_ms": 500}
      }
    }
  }
}

# 2) 실시간 양방향 음성 WebRTC 통화 생성
curl -i ${baseURL}/live \\
  -H "Authorization: Bearer cg_발급받은키" \\
  -H "Content-Type: application/json" \\
  -d '{
    "sdp": "v=0...",
    "session": {
      "model": "gpt-live-1.1-codex",
      "instructions": "한국어로 짧게 답해 주세요.",
      "delegation": {"type": "client"}
    }
  }'`,
      extra: `WebRTC 통화 생성 응답의 Location 헤더에서 call_id를 꺼낸 뒤 ${wsBaseURL}/live/{call_id} 로 사이드밴드 WebSocket을 연결하면 실시간 자막과 이벤트를 받을 수 있습니다.`,
    },
    {
      id: "sdk",
      label: "SDK 연결",
      endpoint: `baseURL = ${baseURL}`,
      summary:
        "OpenAI 공식 SDK나 호환 클라이언트에서는 baseURL만 이 게이트웨이 주소로 바꾸고, API 키에 발급받은 cg_ 키를 넣으면 바로 쓸 수 있습니다.",
      snippet: `import OpenAI from "openai"

const client = new OpenAI({
  baseURL: "${baseURL}",
  apiKey: "cg_발급받은키",
})

const stream = await client.responses.create({
  model: "모델_ID",
  store: false,
  stream: true,
  input: [{ role: "user", content: "안녕하세요" }],
})`,
      extra: "인증은 Authorization: Bearer 헤더만 허용되며 쿼리 문자열(?api_key= 등)은 400으로 거절됩니다.",
    },
  ]

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col gap-1">
        <h3 className="text-sm font-semibold text-foreground">API 요청 가이드</h3>
        <p className="text-xs text-muted-foreground">
          모든 요청 헤더에 Authorization: Bearer cg_키 형식으로 인증합니다. 아래 예시에는 현재 감지된 요청 주소가 자동으로 반영됩니다.
        </p>
      </div>

      <div className="flex flex-col gap-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-col gap-0.5">
            <span className="text-xs font-semibold text-foreground">LLM 전달용 한 줄 가이드</span>
            <span className="text-xs text-muted-foreground">
              다른 LLM이나 코딩 에이전트에 한 줄로 붙여 넣으면 이 게이트웨이 연동 규칙을 바로 전달할 수 있습니다.
            </span>
          </div>
          <CopyButton value={llmOneLineGuide} label="한 줄 복사" selectTarget={promptRef} />
        </div>
        <p
          ref={promptRef}
          className="rounded-lg bg-muted px-3.5 py-2.5 text-xs leading-relaxed break-all text-foreground select-all"
        >
          {llmOneLineGuide}
        </p>
      </div>

      <Tabs value={active} onValueChange={(value) => setActive(value as GuideTab)}>
        <TabsList className="h-auto w-full flex-wrap justify-start gap-1 group-data-vertical/tabs:min-h-10 group-data-vertical/tabs:flex-row">
          {guides.map((item) => (
            <TabsTrigger key={item.id} value={item.id} className={nestedTrigger}>
              {item.label}
            </TabsTrigger>
          ))}
        </TabsList>

        {guides.map((item) => (
          <TabsContent key={item.id} value={item.id} className="mt-3 flex flex-col gap-3">
            <p className="text-xs leading-relaxed text-muted-foreground">{item.summary}</p>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-xs font-medium break-all text-foreground">{item.endpoint}</span>
              <CopyButton value={item.snippet} label="예시 복사" />
            </div>
            <pre className="overflow-x-auto rounded-lg bg-muted px-3.5 py-3 text-xs leading-relaxed text-foreground">
              <code>{item.snippet}</code>
            </pre>
            {item.extra && <p className="text-xs text-muted-foreground">{item.extra}</p>}
          </TabsContent>
        ))}
      </Tabs>
    </div>
  )
}
