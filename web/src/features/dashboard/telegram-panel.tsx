import { SendIcon } from "lucide-react"
import { useState, type FormEvent } from "react"
import { toast } from "sonner"

import { ConfirmAction } from "@/components/confirm-action"
import { Facts } from "@/components/facts"
import { Button } from "@/components/ui/button"
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { useAction } from "@/hooks/use-action"
import { api, type TelegramState } from "@/lib/api"

type TelegramPanelProps = {
  telegram: TelegramState
  refresh: () => Promise<void>
}

export function TelegramPanel({ telegram, refresh }: TelegramPanelProps) {
  return (
    <Card>
      <CardHeader>
        <CardTitle>텔레그램 알림</CardTitle>
        <CardDescription>
          Codex 토큰 자동 연장과 실패 알림, 봇 명령어(/status, /refresh, /login, /keys, /update, /help)를 자동으로 연동합니다. 봇 토큰은 서버 안에 암호화되어 저장됩니다.
        </CardDescription>
        <CardAction>
          <span className={telegram.configured ? "text-xs font-medium text-foreground" : "text-xs text-muted-foreground"}>
            {telegram.configured ? "알림 켜짐" : "설정 안 됨"}
          </span>
        </CardAction>
      </CardHeader>
      <CardContent className="flex flex-col gap-5">
        {telegram.configured && (
          <Facts
            items={[
              { term: "상태", value: "자동 연장 및 실패 알림 켜짐" },
              { term: "유저 ID", value: telegram.chat_id },
              { term: "봇 토큰", value: "암호화되어 저장됨" },
            ]}
          />
        )}
        <TelegramForm
          key={`${telegram.chat_id}:${telegram.has_bot_token ? "1" : "0"}`}
          telegram={telegram}
          refresh={refresh}
        />
      </CardContent>
    </Card>
  )
}

function TelegramForm({ telegram, refresh }: TelegramPanelProps) {
  const { busy, run } = useAction(refresh)
  const [chatId, setChatId] = useState(telegram.chat_id)
  const [botToken, setBotToken] = useState("")

  const trimmedChatId = chatId.trim()
  const trimmedBotToken = botToken.trim()
  const ready = trimmedChatId !== "" && (trimmedBotToken !== "" || telegram.has_bot_token)
  const changed = !telegram.configured || trimmedChatId !== telegram.chat_id || trimmedBotToken !== ""

  const submit = (event: FormEvent) => {
    event.preventDefault()
    void run("save", async () => {
      await api.saveTelegram(trimmedChatId, trimmedBotToken)
      setBotToken("")
      toast.success("텔레그램 알림 설정을 저장했습니다.")
      await refresh()
    })
  }

  return (
    <form onSubmit={submit}>
      <FieldGroup>
        <Field>
          <FieldLabel htmlFor="telegram-chat-id">텔레그램 유저 ID</FieldLabel>
          <Input
            id="telegram-chat-id"
            autoComplete="off"
            placeholder="예: 123456789"
            required
            value={chatId}
            onChange={(e) => setChatId(e.target.value)}
          />
          <FieldDescription>
            알림을 받을 본인 계정의 숫자 유저 ID를 입력하세요. @userinfobot 등에 메시지를 보내 확인할 수 있습니다.
          </FieldDescription>
        </Field>
        <Field>
          <FieldLabel htmlFor="telegram-bot-token">텔레그램 봇 토큰</FieldLabel>
          <Input
            id="telegram-bot-token"
            type="password"
            autoComplete="off"
            placeholder={telegram.has_bot_token ? "바꿀 때만 새 봇 토큰을 입력하세요" : "123456789:ABCdef..."}
            required={!telegram.has_bot_token}
            value={botToken}
            onChange={(e) => setBotToken(e.target.value)}
          />
          <FieldDescription>
            @BotFather에서 발급받은 토큰을 입력하세요. 처음 연결할 때는 해당 봇과 대화를 먼저 시작(/start)해 두어야 합니다.
          </FieldDescription>
        </Field>
        <div className="flex flex-wrap gap-2">
          <Button type="submit" disabled={busy !== null || !ready || !changed}>
            {busy === "save" ? "저장하는 중" : "저장"}
          </Button>
          <Button
            type="button"
            variant="outline"
            disabled={busy !== null || !ready}
            onClick={() =>
              void run("test", async () => {
                await api.testTelegram(trimmedChatId, trimmedBotToken)
                toast.success("테스트 알림을 보냈습니다.")
              })
            }
          >
            <SendIcon />
            {busy === "test" ? "보내는 중" : "테스트 알림 보내기"}
          </Button>
          {telegram.configured && (
            <ConfirmAction
              destructive
              label="알림 끄기"
              title="텔레그램 알림을 끌까요?"
              description="저장된 유저 ID와 봇 토큰을 지웁니다. 다시 입력하면 언제든 켤 수 있습니다."
              confirmLabel="알림 끄기"
              disabled={busy !== null}
              onConfirm={() =>
                run("delete", async () => {
                  await api.deleteTelegram()
                  setChatId("")
                  setBotToken("")
                  toast.success("텔레그램 알림을 껐습니다.")
                  await refresh()
                })
              }
            />
          )}
        </div>
      </FieldGroup>
    </form>
  )
}
