package dockerx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/pkg/stdcopy"
)

// Teste de CONTRATO entre este pacote e a ALLOWLIST do socket-proxy.
//
// Desde 24/11/2026 04:23Z o socket-proxy da Main roda com um template de ACL que
// só deixa passar os endpoints que internal/dockerx chama hoje, e devolve 403
// no resto. Nada no código amarrava esse contrato: trocar ContainerRestart por
// ContainerKill, acrescentar ContainerTop/DiskUsage, ou um bump do SDK que mude
// um path deixava `go test` verde e o erro aparecia só em produção — o painel
// apagando, ou a ação/o /exec respondendo "Error response from daemon: 403".
// Os stubs existentes (execHijackStub, notFoundStub) aceitam qualquer path no
// `default:`, então não pegam isso.
//
// Este teste exercita os 12 métodos públicos do pacote contra um stub que GRAVA
// método e path de cada requisição, e confronta o registro com as regras lidas
// DO PRÓPRIO template versionado em socket-proxy/haproxy.cfg.template — não com
// uma cópia das regex. Se o template mudar, o teste passa a medir a regra nova
// no mesmo commit; se o template sumir ou deixar de casar o formato esperado, o
// teste FALHA (fail-closed) em vez de passar vazio.
//
// Limitações declaradas: cobre só o host LOCAL (o master fala por SSH e não
// passa pelo proxy), e prova a direção que quebra o bot — dockerx chamando o
// que o proxy nega. O inverso (proxy apertado sem o bot saber) continua
// dependendo de regerar o template.

const templateRelPath = "../../socket-proxy/haproxy.cfg.template"

// regrasProxy são as 4 regras do template que governam o que este pacote pode
// chamar: a allowlist de GET, a de POST, o bloqueio da CVE-2026-78122
// (archive/export/top) e o bloqueio de /exec nos conteineres que alcançam o
// host (incluindo o caso "segmento só hex", isto é, exec por ID de container).
type regrasProxy struct {
	getPermitido  *regexp.Regexp
	postPermitido *regexp.Regexp
	negaArquivo   *regexp.Regexp
	negaExec      *regexp.Regexp
}

// regexEntreAspas extrai o padrão da ACL de uma linha do template: haproxy o
// escreve entre aspas simples depois de `-m reg -i`. Devolve "" se a linha não
// tiver esse formato.
func regexEntreAspas(linha string) string {
	ini := strings.Index(linha, "'")
	fim := strings.LastIndex(linha, "'")
	if ini < 0 || fim <= ini {
		return ""
	}
	return linha[ini+1 : fim]
}

// carregaRegrasDoTemplate lê o template versionado e devolve as regras. O `-i`
// do haproxy vira `(?i)` no Go; os padrões em uso são RE2-compatíveis (classes
// de caractere e alternância, sem backreference nem lookahead).
func carregaRegrasDoTemplate(t *testing.T) regrasProxy {
	t.Helper()
	raw, err := os.ReadFile(templateRelPath)
	if err != nil {
		t.Fatalf("não consegui ler %s: %v — o contrato com o proxy não pode ser verificado", templateRelPath, err)
	}

	var r regrasProxy
	compila := func(padrao string) *regexp.Regexp {
		re, err := regexp.Compile("(?i)" + padrao)
		if err != nil {
			t.Fatalf("regex do template não compila no Go (RE2): %q: %v", padrao, err)
		}
		return re
	}

	for _, linha := range strings.Split(string(raw), "\n") {
		l := strings.TrimSpace(linha)
		if !strings.HasPrefix(l, "http-request deny") {
			continue
		}
		p := regexEntreAspas(l)
		if p == "" {
			continue
		}
		switch {
		case strings.Contains(l, "METH_GET !{"):
			r.getPermitido = compila(p)
		case strings.Contains(l, "METH_POST !{"):
			r.postPermitido = compila(p)
		case strings.Contains(p, "archive|export|top"):
			r.negaArquivo = compila(p)
		case strings.Contains(p, "/exec"):
			r.negaExec = compila(p)
		}
	}

	// Fail-closed: regra que não foi encontrada significa template em formato
	// diferente do esperado, e um teste que não acha a regra não prova nada.
	if r.getPermitido == nil || r.postPermitido == nil || r.negaArquivo == nil || r.negaExec == nil {
		t.Fatalf("não achei as 4 regras no %s (GET=%v POST=%v archive=%v exec=%v) — se o template mudou de formato, ajuste este parser; não deixe o teste passar vazio",
			templateRelPath, r.getPermitido != nil, r.postPermitido != nil, r.negaArquivo != nil, r.negaExec != nil)
	}
	return r
}

// idDeContainer e idDeExec são ids de 64 hex como o daemon real devolve. O id
// de exec PRECISA ser hex: as regras do proxy casam `exec/[0-9a-f]+/(start|json)`,
// e um "exec1" de stub passaria pelo teste enquanto produção daria 403.
const (
	idDeContainer = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	idDeExec      = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	alvo          = "alvo"
)

type requisicao struct {
	metodo string
	path   string
}

// contratoStub sobe um stub da API do Docker que responde o mínimo realista
// para os 12 métodos do pacote e grava toda requisição que recebe.
type contratoStub struct {
	mu     sync.Mutex
	vistas []requisicao
}

func (s *contratoStub) registra(r *http.Request) {
	s.mu.Lock()
	// r.URL.Path já vem decodificado pelo net/http, que é o mesmo texto que o
	// `path,url_dec` do haproxy avalia.
	s.vistas = append(s.vistas, requisicao{metodo: r.Method, path: r.URL.Path})
	s.mu.Unlock()
}

func (s *contratoStub) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.vistas)
}

func (s *contratoStub) snapshot() []requisicao {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]requisicao, len(s.vistas))
	copy(out, s.vistas)
	return out
}

func novoContratoStub(t *testing.T) (*Client, *contratoStub) {
	t.Helper()
	stub := &contratoStub{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.registra(r)
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/_ping"):
			w.Header().Set("API-Version", "1.44")
			w.WriteHeader(http.StatusOK)

		case strings.HasSuffix(p, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"NCPU": 4, "MemTotal": int64(8 << 30)})

		case strings.HasSuffix(p, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     idDeContainer,
				"Names":  []string{"/" + alvo},
				"Image":  "imagem:tag",
				"State":  "running",
				"Status": "Up 3 days",
			}})

		case strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/stats"):
			w.Header().Set("Content-Type", "application/json")
			// Dois frames: stat() descarta o primeiro e usa o segundo.
			frame := `{"cpu_stats":{"cpu_usage":{"total_usage":200},"system_cpu_usage":2000,"online_cpus":4},` +
				`"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":1000},` +
				`"memory_stats":{"usage":1048576,"limit":268435456}}`
			_, _ = w.Write([]byte(frame + "\n" + frame + "\n"))

		case strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/logs"):
			sw := stdcopy.NewStdWriter(w, stdcopy.Stdout)
			_, _ = sw.Write([]byte("linha de log\n"))

		case strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     idDeContainer,
				"Config": map[string]any{"Tty": false},
				"State":  map[string]any{"Status": "running"},
			})

		case strings.Contains(p, "/containers/") && strings.HasSuffix(p, "/exec"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": idDeExec})

		case strings.Contains(p, "/exec/") && strings.HasSuffix(p, "/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "servidor de teste não suporta hijack", http.StatusInternalServerError)
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			sw := stdcopy.NewStdWriter(buf, stdcopy.Stdout)
			_, _ = sw.Write([]byte("saida\n"))
			_ = buf.Flush()

		case strings.Contains(p, "/exec/") && strings.HasSuffix(p, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ExitCode": 0, "Running": false})

		default:
			// start/stop/restart/pause/unpause e qualquer coisa que o pacote
			// passe a chamar: 204 sem corpo. O contrato é medido pelo REGISTRO,
			// não pela resposta.
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)

	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	c, err := NewLocal("main", "Main")
	if err != nil {
		t.Fatalf("NewLocal contra o stub: %v", err)
	}
	return c, stub
}

// TestEndpointsDoDockerxCabemNaAllowlistDoProxy é o teste de contrato. Exercita
// os 12 métodos públicos do pacote e exige que TODA requisição produzida caiba
// nas regras do template do socket-proxy.
func TestEndpointsDoDockerxCabemNaAllowlistDoProxy(t *testing.T) {
	regras := carregaRegrasDoTemplate(t)
	c, stub := novoContratoStub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Cada fase é um método público do pacote. A contagem de requisições antes e
	// depois dá a COBERTURA: fase que não gera requisição nenhuma não provou
	// nada sobre o contrato, e sem essa checagem o teste passaria verde se um
	// método parasse de ser exercitado (ou de falar com o daemon).
	fases := []struct {
		nome string
		call func() error
	}{
		{"Ping", func() error { return c.Ping(ctx) }},
		{"Info", func() error { _, _, err := c.Info(ctx); return err }},
		{"List", func() error { _, err := c.List(ctx); return err }},
		{"Names", func() error { _, err := c.Names(ctx); return err }},
		{"State", func() error { _, err := c.State(ctx, alvo); return err }},
		{"Start", func() error { return c.Start(ctx, alvo) }},
		{"Stop", func() error { return c.Stop(ctx, alvo, 5) }},
		{"Restart", func() error { return c.Restart(ctx, alvo, 5) }},
		{"Pause", func() error { return c.Pause(ctx, alvo) }},
		{"Unpause", func() error { return c.Unpause(ctx, alvo) }},
		{"Logs", func() error { _, err := c.Logs(ctx, alvo, 30*time.Minute); return err }},
		{"Exec", func() error { _, _, err := c.Exec(ctx, alvo, "echo oi"); return err }},
		{"CollectStats", func() error {
			lista, err := c.List(ctx)
			if err != nil {
				return err
			}
			c.CollectStats(ctx, lista)
			return nil
		}},
	}

	for _, f := range fases {
		antes := stub.total()
		// Erro contra o stub NÃO falha o teste, de propósito: o stub responde o
		// mínimo e o assunto aqui é o PATH, não o corpo. Fatalar aqui tornaria
		// este teste inútil justamente no caso que ele existe para pegar — um
		// endpoint NOVO, que o stub não conhece, devolve erro de decode e
		// mascararia a violação de allowlist com uma mensagem sem relação
		// (medido: trocar Info por DiskUsage falhava com "Error retrieving disk
		// usage: EOF" em vez de apontar o 403 de /system/df). Fica no log do
		// teste, para quem for diagnosticar.
		if err := f.call(); err != nil {
			t.Logf("%s devolveu erro contra o stub (informativo; o contrato é medido pelo path): %v", f.nome, err)
		}
		if stub.total() == antes {
			t.Fatalf("COBERTURA: %s não gerou requisição nenhuma — o contrato dela não foi medido", f.nome)
		}
	}

	vistas := stub.snapshot()
	if len(vistas) == 0 {
		t.Fatal("nenhuma requisição registrada: o stub não foi exercitado")
	}

	for _, r := range vistas {
		switch r.metodo {
		case http.MethodGet, http.MethodHead:
			if !regras.getPermitido.MatchString(r.path) {
				t.Errorf("GET/HEAD %s NÃO casa a allowlist de GET do proxy: em produção isso é 403 (regenere socket-proxy/haproxy.cfg.template com auditor/proxy_bloqueio.py --perfil dsbot, ou volte a chamar um endpoint já permitido)", r.path)
			}
		case http.MethodPost:
			if !regras.postPermitido.MatchString(r.path) {
				t.Errorf("POST %s NÃO casa a allowlist de POST do proxy: em produção isso é 403 (regenere socket-proxy/haproxy.cfg.template com auditor/proxy_bloqueio.py --perfil dsbot)", r.path)
			}
		default:
			// O template nega explicitamente todo método que não é GET nem POST.
			t.Errorf("método %s em %s: o proxy nega qualquer método fora de GET/HEAD/POST", r.metodo, r.path)
		}

		if regras.negaArquivo.MatchString(r.path) {
			t.Errorf("%s %s casa o bloqueio da CVE-2026-78122 (archive/export/top) no proxy", r.metodo, r.path)
		}
		// O proxy nega /exec em conteiner identificado por segmento só-hex (ou
		// seja, por ID) e nos conteineres que alcançam o host. Se o pacote
		// passar a fazer exec por ID em vez de nome, aqui é onde se descobre.
		if regras.negaExec.MatchString(r.path) {
			t.Errorf("%s %s casa o bloqueio de /exec do proxy (exec por ID de container, ou em conteiner que alcança o host)", r.metodo, r.path)
		}
	}
}
