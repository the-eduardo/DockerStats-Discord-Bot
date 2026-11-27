package discord

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/dockerx"
)

// Fiação do fail-closed do defer no ramo DIRETO de handleAction (botões de
// start/pause/unpause do painel) — o último dos quatro caminhos de ciclo de
// vida que ainda executava a ação mesmo com o defer falho. Os outros três já
// são fail-closed: cmdContainerAction (commands.go), o /exec (decisão D1,
// exec_defer_fail_closed_wiring_test.go) e a confirmação de stop/restart
// (confirm_defer_fail_closed_wiring_test.go).
//
// A prova é "o daemon nunca viu o start/pause/unpause", não "o texto da
// auditoria diz que não rodou": contamos as requisições que chegam ao stub da
// API do Docker (acaoContadaHost, do arquivo da confirmação).
//
// Os testes entram pelo ROTEADOR (b.onComponent), não direto no handleAction:
// assim também quebram se alguém desligar o `case strings.HasPrefix(id,
// prefixAct)` de onComponent.

// newAcaoDiretaDeferBot reaproveita o bot de newActionWiringBot (que já monta
// dashboard, confirms e store — o ramo direto termina em refreshAfterAction) e
// só troca o host pelo stub que CONTA as ações de ciclo de vida.
func newAcaoDiretaDeferBot(t *testing.T) (*Bot, *dashboardPostCountingTransport, *atomic.Int32) {
	t.Helper()
	b, rt := newActionWiringBot(t)
	b.cfg.AuditChannelID = "999"
	h, hits := acaoContadaHost(t)
	b.hosts = []*dockerx.Client{h}
	return b, rt, hits
}

// TestAcaoDiretaDeferFalhoNaoExecuta: callback recusado (403) → o daemon não
// recebe nenhum start, a auditoria registra "⛔ não executado" e o log diz por
// quê.
func TestAcaoDiretaDeferFalhoNaoExecuta(t *testing.T) {
	b, rt, hits := newAcaoDiretaDeferBot(t)
	rt.failCallback = true

	saida := capturaLog(func() {
		b.onComponent(actionInteraction("act:start:main:web"))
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
	if !strings.Contains(saida, `ação start "web": defer falhou, ação NAO executada`) {
		t.Fatalf("log não registrou a falha do defer; log = %q", saida)
	}
}

// TestAcaoDiretaDeferFalhoRedigeToken: falha de TRANSPORTE no callback (o
// *url.Error imprime a URL, que carrega o token da interação) → nem o log nem
// a auditoria podem conter o token; e a ação também não roda. Usa pause, para
// que os três verbos do case não fiquem representados só por start.
func TestAcaoDiretaDeferFalhoRedigeToken(t *testing.T) {
	b, rt, hits := newAcaoDiretaDeferBot(t)
	rt.netErrCallback = true

	const segredo = "TOKEN-SECRETO-DA-ACAO-DIRETA-0123456789"
	i := actionInteraction("act:pause:main:web")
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

// TestAcaoDiretaDeferOkExecuta é o controle positivo do contador: com o
// callback vivo, o start CHEGA ao daemon exatamente uma vez. Sem isto, "0
// requisições" nos dois testes acima poderia ser só um stub nunca alcançado —
// ou um limiter que recusa tudo (a classe que a prova por mutação NÃO pega,
// achado do QA no comitê de 25/08/2026).
func TestAcaoDiretaDeferOkExecuta(t *testing.T) {
	b, rt, hits := newAcaoDiretaDeferBot(t)

	_ = capturaLog(func() {
		b.onComponent(actionInteraction("act:start:main:web"))
		b.auditWG.Wait()
	})

	if n := hits.Load(); n != 1 {
		t.Fatalf("com o defer OK o start deveria alcançar o daemon exatamente 1 vez; vieram %d requisições ao stub", n)
	}
	if res := auditResultado(t, &rt.recordingTransport); strings.HasPrefix(strings.TrimPrefix(res, "```\n"), "⛔ não executado") {
		t.Fatalf("defer OK não pode auditar \"não executado\"; Resultado = %q", res)
	}
}
