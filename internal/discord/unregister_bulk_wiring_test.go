package discord

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/bwmarrin/discordgo"

	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/config"
)

// bulkPutTransport grava metodo, path e CORPO de cada chamada REST e responde
// 200 com uma lista vazia (o que a rota de bulk overwrite devolve quando se
// apaga tudo). Nome distinto de ordemTransport/recordingTransport/
// blockingTransport de proposito: colisao de helper entre arquivos de teste ja
// travou branch neste acervo (25/08/2026).
type bulkPutTransport struct {
	mu    sync.Mutex
	calls []bulkCall
}

type bulkCall struct {
	method string
	path   string
	body   string
}

func (t *bulkPutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	t.mu.Lock()
	t.calls = append(t.calls, bulkCall{method: req.Method, path: req.URL.Path, body: body})
	t.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader("[]")),
		Request:    req,
	}, nil
}

func (t *bulkPutTransport) snapshot() []bulkCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]bulkCall, len(t.calls))
	copy(out, t.calls)
	return out
}

// botComTransport monta o Bot minimo que unregisterCommands precisa: sessao com
// o transport do teste, State.User (de onde sai o appID) e o GuildID da config.
func botComTransport(t *testing.T, rt http.RoundTripper, guildID string, registrados int) *Bot {
	t.Helper()
	session, err := discordgo.New("Bot token-de-teste")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	session.Client = &http.Client{Transport: rt}
	session.State.User = &discordgo.User{ID: "app"}

	b := &Bot{session: session, cfg: &config.Config{GuildID: guildID}}
	b.registered = make([]*discordgo.ApplicationCommand, 0, registrados)
	for i := 0; i < registrados; i++ {
		b.registered = append(b.registered, &discordgo.ApplicationCommand{
			ID:   "c" + string(rune('1'+i)),
			Name: "cmd" + string(rune('1'+i)),
		})
	}
	return b
}

// TestUnregisterCommandsFazUmUnicoPUTVazio prova que o shutdown apaga os slash
// commands com UMA ida a REST, e nao com um DELETE por comando. Os 9 DELETE
// sequenciais eram o suspeito dominante dos 22s (de 30 disponiveis) medidos no
// `docker stop` de 23/11/2026 em producao: cada um e uma requisicao sujeita ao
// rate limit de rota do Discord, e o laco nao tinha teto de duracao.
func TestUnregisterCommandsFazUmUnicoPUTVazio(t *testing.T) {
	rt := &bulkPutTransport{}
	b := botComTransport(t, rt, "g1", 9)

	b.unregisterCommands()

	calls := rt.snapshot()
	if len(calls) != 1 {
		t.Fatalf("esperava exatamente 1 chamada REST, veio %d: %+v", len(calls), calls)
	}
	c := calls[0]
	if c.method != http.MethodPut {
		t.Fatalf("metodo = %q, quer PUT (um DELETE por comando e justamente o custo que esta mudanca remove)", c.method)
	}
	if c.path != "/api/v9/applications/app/guilds/g1/commands" {
		t.Fatalf("path = %q, quer a rota de bulk overwrite da guild", c.path)
	}
	// Corpo EXATAMENTE "[]": uma slice nil serializa como `null`, que o Discord
	// rejeita em vez de limpar o escopo — e o shutdown terminaria deixando os 9
	// comandos vivos sem ninguem notar (o erro so vira uma linha de log).
	if c.body != "[]" {
		t.Fatalf("corpo = %q, quer exatamente \"[]\" (lista vazia nao-nil)", c.body)
	}
}

// TestUnregisterCommandsNaoTocaODiscordSemRegistro prova o guard: se o boot nao
// registrou nada (registerCommands falhou na 1a chamada, ou o bot caiu antes
// dela), o shutdown nao faz chamada nenhuma. Sem o guard, um PUT vazio apagaria
// comandos que ESTE processo nunca publicou.
func TestUnregisterCommandsNaoTocaODiscordSemRegistro(t *testing.T) {
	rt := &bulkPutTransport{}
	b := botComTransport(t, rt, "g1", 0)

	b.unregisterCommands()

	if calls := rt.snapshot(); len(calls) != 0 {
		t.Fatalf("sem comando registrado, esperava 0 chamadas REST, veio %d: %+v", len(calls), calls)
	}
}
