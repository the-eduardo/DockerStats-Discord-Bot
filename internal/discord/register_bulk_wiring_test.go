package discord

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// registroEcoTransport grava metodo/path/corpo de cada chamada REST e responde
// 200 ECOANDO o corpo recebido — e o que a rota de bulk overwrite faz quando o
// PUT publica a lista: devolve os comandos criados. Isso importa porque
// registerCommands guarda essa resposta em b.registered, de onde sai o guard do
// unregisterCommands no shutdown.
//
// Nome distinto de bulkPutTransport (unregister_bulk_wiring_test.go, que
// responde SEMPRE "[]") e de recordingTransport/blockingTransport de proposito:
// colisao de helper entre arquivos de teste ja travou branch neste acervo
// (25/08/2026).
type registroEcoTransport struct {
	mu    sync.Mutex
	calls []bulkCall
}

func (t *registroEcoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	t.mu.Lock()
	t.calls = append(t.calls, bulkCall{method: req.Method, path: req.URL.Path, body: body})
	t.mu.Unlock()
	eco := body
	if eco == "" {
		eco = "[]"
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(eco)),
		Request:    req,
	}, nil
}

func (t *registroEcoTransport) snapshot() []bulkCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]bulkCall, len(t.calls))
	copy(out, t.calls)
	return out
}

// TestRegisterCommandsFazUmUnicoPUTComPermissaoZero prova as duas coisas que o
// boot precisa garantir e que nenhum teste cobria:
//
//  1. CUSTO: o registro acontece em UMA ida a REST, nao em uma por comando. Os
//     9 ApplicationCommandCreate sequenciais custaram 21s medidos em producao
//     (25/11/2026: "host remoto master OK" 03:02:56Z -> "9 slash commands
//     registrados" 03:03:17Z), 21s em que o painel e o push do Kuma ainda nao
//     comecaram — dashboard.start() vem depois em Start(). Pior: um 5xx no 6o
//     Create deixava o escopo com 5 comandos publicados e derrubava o Start()
//     -> log.Fatalf -> restart. O PUT e atomico: ou os 9 entram, ou nenhum.
//
//  2. TRAVA DE SEGURANCA: cada um dos comandos publicados leva
//     default_member_permissions = "0", a trava que esconde os comandos de
//     todo membro que nao seja admin/owner. Antes desta mudanca ZERO teste
//     afirmava isso — a asercao era so o campo em commandDefs(), que ninguem
//     checava, e o PUT e justamente o ponto onde o valor vira efeito.
//
// Tambem afirma que b.registered recebe a resposta do PUT: sem isso o guard do
// unregisterCommands (len(b.registered) == 0 -> nao toca o Discord) nunca
// deixaria o shutdown limpar o escopo.
func TestRegisterCommandsFazUmUnicoPUTComPermissaoZero(t *testing.T) {
	rt := &registroEcoTransport{}
	b := botComTransport(t, rt, "g1", 0)

	if err := b.registerCommands(); err != nil {
		t.Fatalf("registerCommands: %v", err)
	}

	calls := rt.snapshot()
	if len(calls) != 1 {
		t.Fatalf("esperava exatamente 1 chamada REST, veio %d (um Create por comando e justamente o custo que esta mudanca remove): %+v", len(calls), resumo(calls))
	}
	c := calls[0]
	if c.method != http.MethodPut {
		t.Fatalf("metodo = %q, quer PUT (POST = voltou ao laco de ApplicationCommandCreate)", c.method)
	}
	if c.path != "/api/v9/applications/app/guilds/g1/commands" {
		t.Fatalf("path = %q, quer a rota de bulk overwrite da guild", c.path)
	}

	var enviados []map[string]any
	if err := json.Unmarshal([]byte(c.body), &enviados); err != nil {
		t.Fatalf("corpo do PUT nao e uma lista JSON de comandos (%v): %q", err, c.body)
	}
	defs := commandDefs()
	// Controle positivo: sem isto, um commandDefs() vazio passaria por todas as
	// asercoes abaixo (nenhum item para conferir) e o bot subiria sem comandos.
	if len(defs) == 0 {
		t.Fatal("commandDefs() voltou vazio: a ancora do teste desapareceu")
	}
	if len(enviados) != len(defs) {
		t.Fatalf("o PUT levou %d comandos, commandDefs() tem %d", len(enviados), len(defs))
	}
	for i, cmd := range enviados {
		nome, _ := cmd["name"].(string)
		if nome == "" {
			t.Fatalf("comando %d do PUT sem nome: %v", i, cmd)
		}
		perm, ok := cmd["default_member_permissions"]
		if !ok {
			t.Fatalf("comando %q foi publicado SEM default_member_permissions: ficaria visivel para qualquer membro", nome)
		}
		if perm != "0" {
			t.Fatalf("comando %q publicado com default_member_permissions = %v, quer \"0\"", nome, perm)
		}
	}

	if len(b.registered) != len(defs) {
		t.Fatalf("b.registered tem %d comandos, quer %d (vazio = o shutdown nao limpa o escopo)", len(b.registered), len(defs))
	}
}

// resumo encolhe a lista de chamadas para a mensagem de falha: com o laco
// antigo sao 9 POST, e imprimir os 9 corpos inteiros esconde o que importa.
func resumo(calls []bulkCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.method+" "+c.path)
	}
	return out
}
