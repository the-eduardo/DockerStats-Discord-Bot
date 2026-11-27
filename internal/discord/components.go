package discord

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/the-eduardo/DockerStats-Discord-Bot/internal/dockerx"
)

// CustomIDs dos componentes. Usamos ":" como separador — caractere que nem os
// nomes de container nem as Keys de host contêm, então o parsing é seguro.
const (
	idSelect  = "dash:select"
	idRefresh = "dash:refresh"
	prefixAct = "act:" // act:<verbo>:<hostKey>:<container>
	prefixCfm = "cfm:" // cfm:<ok|no>:<token>
)

// target codifica host+container no valor de um componente ("hostKey:container").
func target(hostKey, name string) string { return hostKey + ":" + name }

// parseTarget separa "hostKey:container". Sem ":", assume host local ("").
func parseTarget(v string) (hostKey, name string) {
	if k, n, ok := strings.Cut(v, ":"); ok {
		return k, n
	}
	return "", v
}

// maxSelectOptions é o limite do Discord para opções de um select menu.
const maxSelectOptions = 25

// maxSelectValue é o limite do Discord para o Value de uma opção de select.
const maxSelectValue = 100

// hostContainers é a lista de containers de UM host, já coletada — separado
// da chamada de rede (host.List) para que a distribuição de cota entre hosts
// seja uma função pura e testável sem Docker.
type hostContainers struct {
	key, label string
	containers []dockerx.Container
}

// buildSelectOptions distribui os containers de vários hosts em até
// maxSelectOptions opções, em duas passadas: a 1ª garante uma cota justa
// (maxSelectOptions/len(hosts)) para cada host, a 2ª preenche as sobras na
// ordem original dos hosts. Sem isso, um host com muitos containers consome o
// teto sozinho e hosts remotos (menos containers) somem do select.
//
// Container cujo Value ("hostKey:nome") passa de maxSelectValue runes é
// OMITIDO, não truncado: Value truncado é um ALVO DIFERENTE (o prefixo pode
// ser o nome exato de outro container), mesma política fail-closed do
// autocomplete (toChoice) e do /exec (maxCustomID). O container segue
// alcançável pelos slash commands digitando "hostKey:nome".
func buildSelectOptions(hosts []hostContainers, multiHost bool) []discordgo.SelectMenuOption {
	options := make([]discordgo.SelectMenuOption, 0, maxSelectOptions)
	if len(hosts) == 0 {
		return options
	}

	toOption := func(h hostContainers, c dockerx.Container) discordgo.SelectMenuOption {
		label := selectEmoji(c.State) + " " + c.Name
		desc := c.Status
		if multiHost {
			desc = h.label + " · " + c.Status
		}
		return discordgo.SelectMenuOption{
			Label:       truncate(label, 100),
			Value:       target(h.key, c.Name), // <= maxSelectValue: pré-filtrado abaixo
			Description: truncate(desc, 100),
		}
	}

	// Pré-filtro ANTES das passadas (não um `continue` dentro delas): a
	// passada 2 fatia a partir de taken[i], que conta opções ADICIONADAS e não
	// a posição onde a passada 1 parou -- com um `continue`, cada omitido
	// desalinha os dois e a passada 2 re-adiciona opções já presentes
	// (duplicata no select, que o Discord rejeita). Filtrando antes, índice e
	// contagem voltam a coincidir.
	ok := make([][]dockerx.Container, len(hosts))
	for i, h := range hosts {
		for _, c := range h.containers {
			if len([]rune(target(h.key, c.Name))) <= maxSelectValue {
				ok[i] = append(ok[i], c)
			}
		}
	}

	quota := maxSelectOptions / len(hosts)
	taken := make([]int, len(hosts))

	// passada 1: cota garantida por host.
	for i, h := range hosts {
		for _, c := range ok[i] {
			if taken[i] >= quota || len(options) >= maxSelectOptions {
				break
			}
			options = append(options, toOption(h, c))
			taken[i]++
		}
	}

	// passada 2: sobras, na ordem original dos hosts.
	for i, h := range hosts {
		if len(options) >= maxSelectOptions {
			break
		}
		for _, c := range ok[i][taken[i]:] {
			if len(options) >= maxSelectOptions {
				break
			}
			options = append(options, toOption(h, c))
		}
	}

	return options
}

// componentsFrom monta os mesmos controles a partir de uma coleta JÁ FEITA
// (ver dashboardCollect) — usada por render() para não listar os containers
// de cada host uma 2ª vez por ciclo.
func (b *Bot) componentsFrom(hosts []hostContainers) []discordgo.MessageComponent {
	multiHost := len(b.hosts) > 1

	options := buildSelectOptions(hosts, multiHost)

	// O select menu não aceita lista vazia; oferecemos um placeholder inerte.
	disabled := false
	if len(options) == 0 {
		disabled = true
		options = append(options, discordgo.SelectMenuOption{Label: "nenhum container", Value: "_none"})
	}

	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.SelectMenu{
				CustomID:    idSelect,
				Placeholder: "⚙️ Gerenciar um container…",
				Options:     options,
				Disabled:    disabled,
			},
		}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "🔄 Atualizar agora",
				Style:    discordgo.SecondaryButton,
				CustomID: idRefresh,
			},
		}},
	}
}

// actionButtons devolve os botões de ação adequados ao estado do container.
// O customID inclui a Key do host: act:<verbo>:<hostKey>:<container>.
func actionButtons(hostKey, name, state string) []discordgo.MessageComponent {
	t := target(hostKey, name)
	var primary []discordgo.MessageComponent
	switch state {
	case "running":
		primary = []discordgo.MessageComponent{
			discordgo.Button{Label: "🔄 Reiniciar", Style: discordgo.PrimaryButton, CustomID: prefixAct + "restart:" + t},
			discordgo.Button{Label: "⏸️ Pausar", Style: discordgo.SecondaryButton, CustomID: prefixAct + "pause:" + t},
			discordgo.Button{Label: "⏹️ Parar", Style: discordgo.DangerButton, CustomID: prefixAct + "stop:" + t},
		}
	case "paused":
		primary = []discordgo.MessageComponent{
			discordgo.Button{Label: "▶️ Retomar", Style: discordgo.SuccessButton, CustomID: prefixAct + "unpause:" + t},
			discordgo.Button{Label: "⏹️ Parar", Style: discordgo.DangerButton, CustomID: prefixAct + "stop:" + t},
		}
	default: // exited, created, dead...
		primary = []discordgo.MessageComponent{
			discordgo.Button{Label: "▶️ Iniciar", Style: discordgo.SuccessButton, CustomID: prefixAct + "start:" + t},
		}
	}

	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: primary},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "📜 Logs", Style: discordgo.SecondaryButton, CustomID: prefixAct + "logs:" + t},
		}},
	}
}

// onComponent roteia interações de componentes (select menu, botões, confirmação).
func (b *Bot) onComponent(i *discordgo.InteractionCreate) {
	id := i.MessageComponentData().CustomID
	switch {
	case id == idRefresh:
		b.handleRefresh(i)
	case id == idSelect:
		b.handleSelect(i)
	case strings.HasPrefix(id, prefixCfm):
		b.handleConfirm(i, id)
	case strings.HasPrefix(id, prefixAct):
		b.handleAction(i, id)
	}
}

// handleRefresh confirma a interação e força um render imediato do painel.
func (b *Bot) handleRefresh(i *discordgo.InteractionCreate) {
	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredMessageUpdate,
	})
	b.dashboard.refreshNow()
}

// handleSelect responde (efêmero) com os botões de ação do container escolhido.
func (b *Bot) handleSelect(i *discordgo.InteractionCreate) {
	values := i.MessageComponentData().Values
	if len(values) == 0 || values[0] == "_none" {
		b.replyEphemeral(i, "Nenhum container disponível.") // instantâneo: cabe nos 3s, não deferir.
		return
	}

	// Defere JÁ: host.State abaixo é chamada de rede (ContainerInspect via
	// socket-proxy; no host remoto, um `ssh` novo com ConnectTimeout=10s), e o
	// InteractionRespond original era a resposta INICIAL, com janela de 3s do
	// Discord. Mesmo padrão do showLogsEphemeral (ops.go:114-117).
	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	})

	hostKey, name := parseTarget(values[0])
	host := b.hostByKey(hostKey)
	if host == nil {
		b.editResponse(i, "❌ Host desconhecido.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	state, err := host.State(ctx, name)
	if err != nil {
		if errors.Is(err, dockerx.ErrNotFound) {
			b.editResponse(i, "❌ Container `"+name+"` não encontrado em "+host.Label+".")
			return
		}
		// Mesmos parâmetros de embed.go (hostEmbed): %q porque o erro do host
		// REMOTO embute o stderr do sshd/sudo, texto que este bot não controla
		// -- um "\n" ali forjaria uma linha de log inteira; truncateMiddle
		// porque a causa (stderr=...) fica no FIM, depois do argv do ssh.
		log.Printf("select state %s/%q: %q", host.Key, name, truncateMiddle(err.Error(), 60, 240))
		// Mesmo teto do /exec e do /logs (ops.go): err.Error() cru estoura os
		// 2000 chars do Content quando o inspect falha no host REMOTO -- o erro
		// do commandconn traz o argv do ssh e o stderr do sshd/sudo (até 4096
		// bytes) NO FIM, e aí o PATCH volta 400 e o operador fica sem resposta
		// nenhuma. truncateMiddle (não truncate) porque a causa está no fim.
		b.editResponse(i, "⚠️ Falha ao consultar `"+truncate(name, 100)+"` em "+host.Label+": "+truncateMiddle(err.Error(), 200, 700))
		return
	}

	content := "**" + name + "** em _" + host.Label + "_ (" + state + ") — escolha uma ação:"
	comps := actionButtons(hostKey, name, state)
	if _, err := b.session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content:    &content,
		Components: &comps,
	}); err != nil {
		log.Printf("select %s: %s", name, errSafe(i, err))
	}
}

// handleAction trata o clique num botão de ação. Ações destrutivas (parar,
// reiniciar) passam por confirmação; as demais executam direto.
func (b *Bot) handleAction(i *discordgo.InteractionCreate, customID string) {
	// Formato: act:<verbo>:<hostKey>:<container>. Nem verbo, nem hostKey, nem
	// nome contêm ":", então SplitN(4) separa corretamente.
	parts := strings.SplitN(customID, ":", 4)
	if len(parts) != 4 {
		return
	}
	verb, hostKey, name := parts[1], parts[2], parts[3]

	switch verb {
	case "stop", "restart":
		b.startConfirm(i, verb, hostKey, name)
	case "logs":
		b.showLogsEphemeral(i, hostKey, name)
	case "start", "pause", "unpause":
		// Mesmo defer do handleConfirm, pelo mesmo motivo: o updateEphemeral usa
		// InteractionResponseUpdateMessage, que é a resposta INICIAL da interação
		// e tem janela de 3s. runActionAudited pode levar até 60s (start de
		// container lento, daemon ocupado), e aí o Discord mostra "This
		// interaction failed" mesmo com a ação concluindo. O stop/restart já
		// tinham sido corrigidos; este ramo (botão de start/pause/unpause)
		// passou batido nas duas correções anteriores.
		//
		// Fail-closed quando o defer falha, pelo argumento inteiro registrado em
		// handleConfirm (:391-403) e na decisão D1 do /exec (ops.go:288): sem
		// canal de resposta vivo o operador vê "Esta interação falhou" e o
		// container é iniciado/pausado às cegas, e o reflexo é clicar de novo —
		// 2º start/pause no daemon. Era o último caminho de ciclo de vida que
		// ainda falhava aberto.
		//
		// Aqui o registro vai para a auditoria além do log, como no
		// handleConfirm e ao contrário de publishActionResult: runActionAudited
		// NÃO rodou, então não há embed anterior com que duplicar, e este é o
		// único rastro de que houve um clique em ação de ciclo de vida. Fica
		// fora do limiter porque o volume é o mesmo do caminho de SUCESSO (1
		// embed por clique autorizado do owner) — não a amplificação N-para-N
		// que derrubou a auditoria de rate limit em 26/08/2026, onde o limiter
		// já estava CONTENDO a rajada e o embed a reabria no canal.
		if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseDeferredMessageUpdate,
		}); err != nil {
			hostLabel := hostKey
			if h := b.hostByKey(hostKey); h != nil {
				hostLabel = h.Label
			}
			// errSafe obrigatório: o *url.Error de transporte imprime a URL do
			// callback, que carrega o token da interação. %q no name porque ele
			// vem do custom_id do botão (texto livre de quem forja o clique):
			// um "\n" ali forjaria uma linha de log inteira. O verbo não precisa
			// de %q — só os três do case chegam aqui.
			log.Printf("ação %s %q: defer falhou, ação NAO executada: %s", verb, name, errSafe(i, err))
			b.audit(auditEntry{actor: actorName(i), action: verb, host: hostLabel, target: name,
				result: "⛔ não executado: resposta ao Discord falhou (" + errSafe(i, err) + ")"})
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		res := b.runActionAudited(ctx, i, hostKey, verb, name)
		b.publishActionResult(i, verb, name, res)
		b.dashboard.refreshAfterAction()
	default:
		// Verbo desconhecido só chega aqui via custom_id forjado ou mensagem-
		// painel de versão antiga (o bot só emite os 6 verbos acima). Antes
		// disto caía no mesmo ramo de start/pause/unpause: gastava um token do
		// rate limiter, executava runActionAudited (que grava e.action CRU, sem
		// teto nem escape, no campo Ação da auditoria) e ecoava o verbo em
		// Content via runAction's "Ação desconhecida: "+verb. Fail-closed: não
		// audita, não gasta token, não ecoa o verbo do cliente.
		b.updateEphemeral(i, "❌ Ação desconhecida.")
	}
}

// publishActionResult publica o resultado da ação (start/pause/unpause ou
// stop/restart pós-confirmação) e limpa os botões da mensagem. Ao contrário
// do /exec (ops.go:294), aqui a auditoria já saiu DENTRO de runActionAudited
// com este mesmo texto, antes deste edit — um segundo embed repetiria a ação
// no canal de auditoria e poderia ser lido como DUAS execuções. Por isso o
// rastro da falha vai só para o log, nunca para a auditoria, e sempre por
// errSafe: a URL do PATCH de InteractionResponseEdit carrega o token da
// interação.
func (b *Bot) publishActionResult(i *discordgo.InteractionCreate, verb, name, res string) {
	empty := []discordgo.MessageComponent{}
	if _, err := b.session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content:    &res,
		Components: &empty,
	}); err != nil {
		log.Printf("ação %s %q: %s", verb, name, errSafe(i, err))
	}
}

// runActionAudited aplica rate limit, executa a ação e registra na auditoria.
func (b *Bot) runActionAudited(ctx context.Context, i *discordgo.InteractionCreate, hostKey, verb, name string) string {
	hostLabel := hostKey
	if h := b.hostByKey(hostKey); h != nil {
		hostLabel = h.Label
	}
	if !b.limiter.Allow() {
		b.auditRefusal(auditEntry{actor: actorName(i), action: verb, host: hostLabel, target: name})
		return "⏳ Muitas ações em pouco tempo — aguarde alguns segundos."
	}
	res := b.runAction(ctx, hostKey, verb, name)
	b.audit(auditEntry{actor: actorName(i), action: verb, host: hostLabel, target: name, result: res})
	return res
}

// startConfirm troca a mensagem efêmera pelos botões de confirmação.
func (b *Bot) startConfirm(i *discordgo.InteractionCreate, verb, hostKey, name string) {
	label := "parada"
	if verb == "restart" {
		label = "reinício"
	}
	token := b.confirms.add(verb, hostKey, name, i.Interaction)

	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content: "⚠️ Confirmar **" + label + "** de `" + name + "`? (expira em 30s)",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					discordgo.Button{Label: "✅ Confirmar", Style: discordgo.DangerButton, CustomID: prefixCfm + "ok:" + token},
					discordgo.Button{Label: "✖️ Cancelar", Style: discordgo.SecondaryButton, CustomID: prefixCfm + "no:" + token},
				}},
			},
		},
	})
}

// handleConfirm executa (ou cancela) a ação após a confirmação.
func (b *Bot) handleConfirm(i *discordgo.InteractionCreate, customID string) {
	parts := strings.SplitN(customID, ":", 3) // cfm:<ok|no>:<token>
	if len(parts) != 3 {
		return
	}
	decision, token := parts[1], parts[2]

	p, ok := b.confirms.pop(token)
	if !ok {
		b.updateEphemeral(i, "⌛ Confirmação expirada.")
		return
	}
	if decision == "no" {
		b.updateEphemeral(i, "✖️ `"+p.name+"` — ação cancelada.")
		return
	}

	// Defere JÁ: restart/stop podem levar mais que a janela de 3s do Discord
	// (ex.: container que ignora SIGTERM segura o stop até SHUTDOWN_TIMEOUT).
	// Sem o defer, o Discord mostra "This interaction failed" mesmo com a
	// ação concluindo com sucesso.
	//
	// Fail-closed quando o defer falha, mesmo argumento da decisão D1 do /exec
	// (ops.go:288, em produção desde 21/11/2026): sem canal de resposta vivo o
	// operador vê "Esta interação falhou" e o container é parado/reiniciado às
	// cegas — e o reflexo natural é refazer pelo painel (select → stop →
	// confirmar), o que entrega um 2º restart. O preço é o lado seguro de um
	// erro ambíguo (o Discord aceitou e a resposta se perdeu): a ação não roda
	// e, como o token já foi consumido pelo pop acima, refazer exige confirmar
	// de novo. Aqui o registro vai para a auditoria além do log — ao contrário
	// de publishActionResult, runActionAudited NÃO rodou, então não há embed
	// anterior com que duplicar, e este é o único rastro de que houve um clique
	// de confirmação em ação destrutiva. Um clique = no máximo um embed, então
	// não reintroduz a amplificação que derrubou a auditoria de rate limit em
	// 26/08/2026.
	if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredMessageUpdate,
	}); err != nil {
		hostLabel := p.hostKey
		if h := b.hostByKey(p.hostKey); h != nil {
			hostLabel = h.Label
		}
		// errSafe obrigatório: o *url.Error de transporte imprime a URL do
		// callback, que carrega o token da interação. %q no name porque ele vem
		// do custom_id do botão (texto livre de quem forja o clique): um "\n"
		// ali forjaria uma linha de log inteira.
		log.Printf("confirmação %s %q: defer falhou, ação NAO executada: %s", p.verb, p.name, errSafe(i, err))
		b.audit(auditEntry{actor: actorName(i), action: p.verb, host: hostLabel, target: p.name,
			result: "⛔ não executado: resposta ao Discord falhou (" + errSafe(i, err) + ")"})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := b.runActionAudited(ctx, i, p.hostKey, p.verb, p.name)
	b.publishActionResult(i, p.verb, p.name, res)
	b.dashboard.refreshAfterAction()
}

// runAction executa a operação de ciclo de vida no host indicado e devolve a
// mensagem de resultado. Reutilizada pelos botões, confirmação e slash commands.
func (b *Bot) runAction(ctx context.Context, hostKey, verb, name string) string {
	host := b.hostByKey(hostKey)
	if host == nil {
		return "❌ Host desconhecido."
	}
	timeout := int(b.cfg.ShutdownTimeout.Seconds())

	var err error
	var done string
	switch verb {
	case "start":
		err, done = host.Start(ctx, name), "iniciado"
	case "restart":
		err, done = host.Restart(ctx, name, timeout), "reiniciado"
	case "stop":
		err, done = host.Stop(ctx, name, timeout), "parado"
	case "pause":
		err, done = host.Pause(ctx, name), "pausado"
	case "unpause":
		err, done = host.Unpause(ctx, name), "retomado"
	default:
		return "Ação desconhecida: " + verb
	}

	switch {
	case errors.Is(err, dockerx.ErrNotFound):
		// Mesmo teto do ramo de erro abaixo, e por este ramo é que passa um
		// nome longo DIGITADO: cmdContainerAction (commands.go) recebe o nome
		// da opção `container`, que tem Autocomplete mas NÃO tem MaxLength --
		// é texto livre --, e um nome inexistente dá 404 no inspect do
		// ensureExists, ou seja, ErrNotFound, não o `err != nil` de baixo. Sem
		// o truncate, o Content do PATCH passava dos 2000, o Discord
		// respondia 400 e o operador ficava sem resposta nenhuma (a falha do
		// PATCH aqui só vai para o log, por decisão registrada em
		// publishActionResult). O ramo de sucesso não precisa: só é alcançado
		// com um container que existe, logo nome real.
		return "❌ Container `" + truncate(name, 100) + "` não encontrado em " + host.Label + "."
	case err != nil:
		// Mesmo teto do /exec e do /logs (ops.go): esta string é ao mesmo tempo
		// o Content do PATCH (publishActionResult) e o Resultado da auditoria
		// (runActionAudited). Com err.Error() cru, um erro longo -- o do ssh
		// remoto traz o argv e o stderr do sshd/sudo, até 4096 bytes, NO FIM --
		// estourava os 2000 chars do Content (PATCH 400, operador sem resposta,
		// porque a falha do PATCH aqui só vai para o log, por decisão
		// registrada em publishActionResult) e perdia a causa na auditoria, que
		// corta o Resultado em 1000 pelo PREFIXO. O `name` entra truncado
		// porque cmdContainerAction (commands.go) o recebe de autocomplete, que
		// é TEXTO LIVRE sem MaxLength: só truncar o erro não fecharia o teto.
		return "⚠️ Erro ao " + verb + " `" + truncate(name, 100) + "` em " + host.Label + ": " + truncateMiddle(err.Error(), 200, 700)
	default:
		return "✅ `" + name + "` " + done + " em " + host.Label + "."
	}
}

// updateEphemeral edita a mensagem efêmera atual, removendo seus componentes.
func (b *Bot) updateEphemeral(i *discordgo.InteractionCreate, content string) {
	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    content,
			Components: []discordgo.MessageComponent{},
		},
	})
}
