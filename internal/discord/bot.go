// Package discord implementa o bot: sessão, registro de slash commands e
// roteamento de interações. Toda ação passa por checagem de OwnerID.
package discord

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/config"
	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/dockerx"
	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/store"
)

// Bot agrega a sessão do Discord e as dependências (config + hosts + painel).
type Bot struct {
	cfg     *config.Config
	hosts   []*dockerx.Client // [0] é sempre o host local
	session *discordgo.Session
	store   *store.Store

	dashboard *Dashboard
	confirms  *confirmManager
	limiter   *rateLimiter
	refusals  refusalAudit // agrega recusas por rate limit num embed por janela

	// auditWG conta as gravacoes de auditoria em voo. audit() e assincrono de
	// proposito (nao pode atrasar a acao principal), mas sem este contador o
	// Stop() fecha a sessao e o main retorna enquanto ainda ha POST pendente —
	// e o registro se perde EXATAMENTE no evento que mais importa: o SIGTERM de
	// um deploy, restart ou OOM. Achado do painel Dev Senior em 25/08/2026.
	auditWG sync.WaitGroup

	registered []*discordgo.ApplicationCommand
}

// New cria o bot, os clients Docker (local + remotos), o store e o painel.
func New(cfg *config.Config) (*Bot, error) {
	s, err := discordgo.New("Bot " + cfg.Token)
	if err != nil {
		return nil, err
	}
	s.Identify.Intents = discordgo.IntentsGuilds

	st, err := store.New(cfg.DataDir)
	if err != nil {
		return nil, err
	}

	local, err := dockerx.NewLocal("main", cfg.Hostname)
	if err != nil {
		return nil, err
	}
	hosts := []*dockerx.Client{local}
	for _, r := range cfg.Remotes {
		// A Key é o endereço do host em custom_id/Value ("hostKey:container") e
		// hostByKey devolve o PRIMEIRO match: Key repetida (inclusive "main", a
		// do host local) roteia stop/restart/exec para o host ERRADO, e Key com
		// ":" quebra parseTarget. Fail-closed: o host fica de fora e o log diz
		// por quê.
		if strings.Contains(r.Key, ":") {
			log.Printf("host remoto %q ignorado: Key não pode conter ':'", r.Key)
			continue
		}
		dup := false
		for _, h := range hosts {
			if h.Key == r.Key {
				dup = true
				break
			}
		}
		if dup {
			log.Printf("host remoto %q ignorado: Key já usada por outro host (\"main\" é reservada ao host local)", r.Key)
			continue
		}
		rc, err := dockerx.NewRemote(r.Key, r.Label, r.Host, r.SSHKey)
		if err != nil {
			log.Printf("host remoto %q ignorado: %v", r.Key, err)
			continue
		}
		hosts = append(hosts, rc)
		log.Printf("host remoto adicionado: %s (%s)", r.Key, r.Host)
	}

	b := &Bot{cfg: cfg, hosts: hosts, session: s, store: st}
	b.dashboard = newDashboard(b)
	b.confirms = newConfirmManager(b)
	b.limiter = newRateLimiter(8, 0.5) // rajada de 8, ~30 ações/min

	// A allow-list vazia mantem o /exec irrestrito (execAllowed, ops.go:222). E um
	// modo valido, mas nunca deve passar despercebido: registra no boot.
	if len(cfg.ExecAllowlist) == 0 {
		log.Printf("AVISO: EXEC_ALLOWLIST vazia — /exec aceita QUALQUER comando nos hosts gerenciados")
	}

	// Item com espaco NUNCA casa: execAllowed (ops.go) compara
	// strings.Fields(cmd)[0] -- um unico token -- com o item INTEIRO da lista.
	// "ps aux" na EXEC_ALLOWLIST e regra morta: o comando `ps aux` chega como
	// fields[0]=="ps" e e BLOQUEADO, com mensagem confusa para quem le o compose.
	for _, item := range cfg.ExecAllowlist {
		if strings.ContainsAny(item, " \t") {
			log.Printf("AVISO: EXEC_ALLOWLIST item %q e inalcancavel — a comparacao e por PRIMEIRO TOKEN; use %q", item, strings.Fields(item)[0])
		}
	}

	s.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) {
		log.Printf("Conectado como %s#%s", r.User.Username, r.User.Discriminator)
	})
	s.AddHandler(b.onInteraction)
	return b, nil
}

// localHost devolve o client do host local.
func (b *Bot) localHost() *dockerx.Client { return b.hosts[0] }

// hostByKey busca um host pela sua Key (retorna nil se não existir).
func (b *Bot) hostByKey(key string) *dockerx.Client {
	if key == "" {
		return b.localHost()
	}
	for _, h := range b.hosts {
		if h.Key == key {
			return h
		}
	}
	return nil
}

// Start abre a conexão, registra os slash commands e sobe o loop do painel.
func (b *Bot) Start() error {
	if err := b.openWithRetry(); err != nil {
		return err
	}

	// Falha cedo só se o host LOCAL estiver inacessível; remotos são resilientes.
	// Retry com backoff cobre o caso do socket-proxy ainda não ter subido num
	// boot a frio da VPS (ver claude-agents/local-triage, 2026-07-27).
	if err := b.pingLocalWithRetry(); err != nil {
		return err
	}

	b.pingRemotes()

	if err := b.registerCommands(); err != nil {
		return err
	}
	b.dashboard.start()
	return nil
}

// pingRemotes faz o ping (não fatal) dos hosts remotos, só para registrar o
// estado no log do boot. Está fora de Start() porque Start() não é seam de
// teste: o openWithRetry acima abre a sessão do Discord (rede de verdade).
func (b *Bot) pingRemotes() {
	for _, h := range b.hosts[1:] {
		pctx, pcancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := h.Ping(pctx); err != nil {
			// Mesmos parâmetros de embed.go (hostEmbed) e do select
			// (components.go): %q porque o erro do host REMOTO vem do
			// commandconn do docker/cli e embute o argv do ssh mais o
			// `stderr=` do sshd/sudo (até 4096 bytes), texto que este bot não
			// controla -- um "\n" ali vira N entradas no json-file e pode
			// imitar o prefixo de uma linha legítima. truncateMiddle (e não
			// truncate) porque a causa fica no FIM, depois do argv.
			log.Printf("host remoto %q INACESSÍVEL: %q", h.Key, truncateMiddle(err.Error(), 60, 240))
		} else {
			log.Printf("host remoto %q OK", h.Key)
		}
		pcancel()
	}
}

// pingLocalWithRetry tenta o Ping do host local com backoff curto (2s, 4s,
// 8s, 16s, 16s; teto ~40s), para tolerar o socket-proxy ainda subindo num
// boot a frio. Se todas as tentativas falharem, devolve o último erro.
func (b *Bot) pingLocalWithRetry() error {
	delays := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second}
	var lastErr error
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		lastErr = b.localHost().Ping(ctx)
		cancel()
		if lastErr == nil {
			return nil
		}
		if attempt >= len(delays) {
			return lastErr
		}
		log.Printf("ping do host local falhou (tentativa %d/%d): %v — nova tentativa em %s", attempt+1, len(delays)+1, lastErr, delays[attempt])
		time.Sleep(delays[attempt])
	}
}

// openWithRetry abre a sessao do gateway com o mesmo backoff curto do ping
// local. Sem ele, um timeout de TLS transitorio na conexao inicial sobe ate o
// log.Fatalf de main.go e o container reinicia inteiro (visto em 28/07/2026);
// com o retry, a mesma falha custa alguns segundos de espera.
func (b *Bot) openWithRetry() error {
	delays := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second}
	var lastErr error
	for attempt := 0; ; attempt++ {
		lastErr = b.session.Open()
		if lastErr == nil {
			return nil
		}
		if attempt >= len(delays) {
			return lastErr
		}
		log.Printf("abertura da sessao falhou (tentativa %d/%d): %v - nova tentativa em %s", attempt+1, len(delays)+1, lastErr, delays[attempt])
		time.Sleep(delays[attempt])
	}
}

// Stop para o painel, remove os comandos registrados e fecha tudo.
// esperaAuditoria bloqueia ate as gravacoes de auditoria em voo terminarem ou
// ate o prazo estourar. Devolve false no timeout — o chamador loga e segue, em
// vez de segurar o shutdown para sempre.
func esperaAuditoria(wg *sync.WaitGroup, prazo time.Duration) bool {
	pronto := make(chan struct{})
	go func() { defer close(pronto); wg.Wait() }()
	select {
	case <-pronto:
		return true
	case <-time.After(prazo):
		return false
	}
}

func (b *Bot) Stop() {
	b.dashboard.stop()
	// Drenar a auditoria ANTES de unregisterCommands: essa remocao e uma ida a
	// REST (1 PUT desde 24/11/2026; eram 9 DELETE sequenciais) e o discordgo
	// retenta 5xx/dorme no 429, entao a duracao dela NAO e limitada — se ela
	// comer o orcamento de 30s do SIGTERM->SIGKILL (stop_grace_period do
	// compose), o processo leva SIGKILL antes do POST de auditoria sair,
	// exatamente no cenario (Discord degradado) em que o registro mais importa.
	// Em producao, 23/11/2026, o shutdown com os 9 DELETE levou 22s dos 30
	// disponiveis com o Discord saudavel. Uma janela de recusa aberta
	// vira POST agora: sem isso, um restart no meio de uma rajada perde o
	// registro agregado (o mesmo defeito que motivou esta mudanca, so que na
	// recusa em vez da acao).
	b.flushRefusals()
	// ANTES de fechar a sessao: o POST de auditoria usa a REST do discordgo, e
	// session.Close() derruba o gateway sem esperar requisicao em voo.
	if !esperaAuditoria(&b.auditWG, 5*time.Second) {
		log.Println("timeout esperando a auditoria pendente terminar de gravar")
	}
	b.unregisterCommands()
	if err := b.session.Close(); err != nil {
		log.Printf("erro ao fechar sessão: %v", err)
	}
	for _, h := range b.hosts {
		_ = h.Close()
	}
}

// isOwner garante que apenas o dono configurado interaja com o bot.
func (b *Bot) isOwner(i *discordgo.InteractionCreate) bool {
	var userID string
	switch {
	case i.Member != nil && i.Member.User != nil:
		userID = i.Member.User.ID
	case i.User != nil:
		userID = i.User.ID
	}
	return userID != "" && userID == b.cfg.OwnerID
}

// logDenied registra no LOG (não no canal de auditoria) uma interação barrada
// pelo portão isOwner. O sink é o stdout do container (json-file 10m x3 ->
// Alloy/Loki): um clique negado é disparável por qualquer membro que enxergue
// o painel público, e um embed por clique reintroduziria a amplificação que
// reprovou a branch de 26/08. Não registra i.Data: o comando/modal de um
// não-owner nunca foi executado e não precisa virar linha de log.
func (b *Bot) logDenied(i *discordgo.InteractionCreate) {
	var userID string
	switch {
	case i.Member != nil && i.Member.User != nil:
		userID = i.Member.User.ID
	case i.User != nil:
		userID = i.User.ID
	}
	// %q em tudo: username e texto controlado por terceiro — sem aspas, um
	// caractere de controle forja uma linha de log inteira.
	log.Printf("interação NEGADA (não-owner): tipo=%d usuario=%q id=%q canal=%q",
		i.Type, truncate(actorName(i), 64), truncate(userID, 32), truncate(i.ChannelID, 32))
}
