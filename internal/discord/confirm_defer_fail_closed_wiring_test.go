package discord

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/dockerx"
)

// Fiação do fail-closed do defer na CONFIRMAÇÃO (stop/restart pelo painel),
// o irmão do que o /exec já tem desde 21/11/2026 (exec_defer_fail_closed_
// wiring_test.go, decisão D1). A prova é "o daemon nunca viu o stop/restart",
// não "o texto da auditoria diz que não rodou": contamos as requisições que
// chegam ao stub da API do Docker.
//
// O teste entra pelo ROTEADOR (b.onComponent), não direto no handleConfirm:
// assim ele também quebra se alguém desligar o `case strings.HasPrefix(id,
// prefixCfm)` de onComponent.

// acaoContadaHost sobe um stub da API do Docker que conta os POST de ciclo de
// vida (/containers/{id}/stop, /restart, /start, /pause e /unpause) e responde
// ao inspect do ensureExists com um container running. O POST responde 500 de
// propósito: aqui só interessa SE o daemon foi alcançado, não o resultado da
// ação. Compartilhado com acao_direta_defer_fail_closed_wiring_test.go, que
// cobre o ramo start/pause/unpause de handleAction — os testes de confirmação
// deste arquivo só disparam restart, então contar os verbos diretos não muda o
// que eles medem.
func acaoContadaHost(t *testing.T) (*dockerx.Client, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/stop") ||
			strings.HasSuffix(r.URL.Path, "/restart") ||
			strings.HasSuffix(r.URL.Path, "/start") ||
			strings.HasSuffix(r.URL.Path, "/pause") ||
			strings.HasSuffix(r.URL.Path, "/unpause")):
			hits.Add(1)
			http.Error(w, `{"message":"stub"}`, http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.44")
			w.WriteHeader(http.StatusOK)
		// ANTES do inspect: "/v1.44/containers/json" casa os dois padrões
		// (contém "/containers/" e termina em "/json"), e devolver o objeto do
		// inspect onde o List espera um array faz a coleta do painel falhar.
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"deadbeef","Config":{"Tty":false},"State":{"Status":"running"}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	h, err := dockerx.NewLocal("main", "Main")
	if err != nil {
		t.Fatalf("dockerx.NewLocal contra o stub: %v", err)
	}
	return h, &hits
}

// newConfirmDeferBot reaproveita o bot de newActionWiringBot (que já monta
// dashboard, confirms e store — handleConfirm termina em refreshAfterAction) e
// só troca o host pelo stub que CONTA as ações de ciclo de vida.
func newConfirmDeferBot(t *testing.T) (*Bot, *dashboardPostCountingTransport, *atomic.Int32) {
	t.Helper()
	b, rt := newActionWiringBot(t)
	b.cfg.AuditChannelID = "999"
	h, hits := acaoContadaHost(t)
	b.hosts = []*dockerx.Client{h}
	return b, rt, hits
}

// pendenteDeConfirmacao registra uma confirmação pendente de restart para
// msg-d e devolve o custom_id do clique em ✅. Criada direto no
// confirmManager, não via handleAction: o startConfirm também responde à
// interação, e com o knob de falha ligado ele nunca chegaria a registrar o
// pendente que este teste precisa exercitar.
func pendenteDeConfirmacao(b *Bot) string {
	token := b.confirms.add("restart", "main", "web", confirmClick("act:restart:main:web", "msg-d").Interaction)
	return prefixCfm + "ok:" + token
}

// TestConfirmDeferFalhoNaoExecuta: callback recusado (403) → o daemon não
// recebe nenhum stop/restart, a auditoria registra "⛔ não executado" e o log
// diz por quê.
func TestConfirmDeferFalhoNaoExecuta(t *testing.T) {
	b, rt, hits := newConfirmDeferBot(t)
	cid := pendenteDeConfirmacao(b)
	rt.failCallback = true

	saida := capturaLog(func() {
		b.onComponent(confirmClick(cid, "msg-d"))
		b.auditWG.Wait()
	})

	if n := hits.Load(); n != 0 {
		t.Fatalf("defer falhou mas o daemon recebeu %d requisição(ões) de ciclo de vida — a ação rodou às cegas", n)
	}
	res := auditResultado(t, &rt.recordingTransport)
	// audit() cerca o Resultado em bloco de código: o prefixo vem depois da cerca.
	if !strings.HasPrefix(strings.TrimPrefix(res, "```\n"), "⛔ não executado") {
		t.Fatalf("auditoria deveria começar com \"⛔ não executado\"; Resultado = %q", res)
	}
	if !strings.Contains(saida, `confirmação restart "web": defer falhou, ação NAO executada`) {
		t.Fatalf("log não registrou a falha do defer; log = %q", saida)
	}
}

// TestConfirmDeferFalhoRedigeToken: falha de TRANSPORTE no callback (o
// *url.Error imprime a URL, que carrega o token da interação) → nem o log nem
// a auditoria podem conter o token; e a ação também não roda.
func TestConfirmDeferFalhoRedigeToken(t *testing.T) {
	b, rt, hits := newConfirmDeferBot(t)
	cid := pendenteDeConfirmacao(b)
	rt.netErrCallback = true

	const segredo = "TOKEN-SECRETO-DA-CONFIRMACAO-0123456789"
	i := confirmClick(cid, "msg-d")
	i.Interaction.Token = segredo
	saida := capturaLog(func() {
		b.onComponent(i)
		b.auditWG.Wait()
	})

	if n := hits.Load(); n != 0 {
		t.Fatalf("defer falhou (transporte) mas o daemon recebeu %d requisição(ões) de ciclo de vida", n)
	}
	if strings.Contains(saida, segredo) {
		t.Fatalf("token da interação vazou no log: %q", saida)
	}
	res := auditResultado(t, &rt.recordingTransport)
	if strings.Contains(res, segredo) {
		t.Fatalf("token da interação vazou na auditoria: %q", res)
	}
	// Contraprova positiva no MESMO alvo: a URL do callback chegou ao texto
	// (senão a ausência do token não provaria nada) e foi redigida.
	if !strings.Contains(saida, "<token-redigido>") || !strings.Contains(res, "<token-redigido>") {
		t.Fatalf("esperava a URL do callback com <token-redigido> no log e na auditoria; log=%q res=%q", saida, res)
	}
}

// TestConfirmDeferOkExecuta é o controle positivo do contador: com o callback
// vivo, o restart CHEGA ao daemon exatamente uma vez. Sem isto, "0
// requisições" nos dois testes acima poderia ser só um stub nunca alcançado —
// ou um limiter que recusa tudo (a classe que a prova por mutação NÃO pega,
// achado do QA no comitê de 25/08/2026).
func TestConfirmDeferOkExecuta(t *testing.T) {
	b, rt, hits := newConfirmDeferBot(t)
	cid := pendenteDeConfirmacao(b)

	_ = capturaLog(func() {
		b.onComponent(confirmClick(cid, "msg-d"))
		b.auditWG.Wait()
	})

	if n := hits.Load(); n != 1 {
		t.Fatalf("com o defer OK o restart deveria alcançar o daemon exatamente 1 vez; vieram %d requisições ao stub", n)
	}
	if res := auditResultado(t, &rt.recordingTransport); strings.HasPrefix(strings.TrimPrefix(res, "```\n"), "⛔ não executado") {
		t.Fatalf("defer OK não pode auditar \"não executado\"; Resultado = %q", res)
	}
}
