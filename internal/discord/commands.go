package discord

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// noPerm = 0 → por padrão nenhum membro vê os comandos (só admins/owner).
// Combinado com a checagem de OwnerID, garante o uso privado.
var noPerm int64 = 0

// commandDefs descreve os slash commands da Fase 1.
func commandDefs() []*discordgo.ApplicationCommand {
	containerOpt := &discordgo.ApplicationCommandOption{
		Type:         discordgo.ApplicationCommandOptionString,
		Name:         "container",
		Description:  "Nome do container",
		Required:     true,
		Autocomplete: true,
	}
	return []*discordgo.ApplicationCommand{
		{
			Name:                     "status",
			Description:              "Mostra CPU/RAM/disco do host e o estado dos containers",
			DefaultMemberPermissions: &noPerm,
		},
		{
			Name:                     "dashboard",
			Description:              "Fixa neste canal o painel auto-atualizável de status e controle",
			DefaultMemberPermissions: &noPerm,
		},
		{
			Name:                     "start",
			Description:              "Inicia um container",
			DefaultMemberPermissions: &noPerm,
			Options:                  []*discordgo.ApplicationCommandOption{containerOpt},
		},
		{
			Name:                     "stop",
			Description:              "Para um container (graceful)",
			DefaultMemberPermissions: &noPerm,
			Options:                  []*discordgo.ApplicationCommandOption{containerOpt},
		},
		{
			Name:                     "restart",
			Description:              "Reinicia um container",
			DefaultMemberPermissions: &noPerm,
			Options:                  []*discordgo.ApplicationCommandOption{containerOpt},
		},
		{
			Name:                     "pause",
			Description:              "Pausa (suspende) um container",
			DefaultMemberPermissions: &noPerm,
			Options:                  []*discordgo.ApplicationCommandOption{containerOpt},
		},
		{
			Name:                     "unpause",
			Description:              "Retoma um container pausado",
			DefaultMemberPermissions: &noPerm,
			Options:                  []*discordgo.ApplicationCommandOption{containerOpt},
		},
		{
			Name:                     "logs",
			Description:              "Mostra os logs recentes de um container",
			DefaultMemberPermissions: &noPerm,
			Options: []*discordgo.ApplicationCommandOption{
				containerOpt,
				{
					Type:        discordgo.ApplicationCommandOptionInteger,
					Name:        "minutes",
					Description: "Janela de tempo em minutos (padrão 30, máx 1440)",
					Required:    false,
				},
			},
		},
		{
			Name:                     "exec",
			Description:              "Executa um comando dentro de um container (via modal)",
			DefaultMemberPermissions: &noPerm,
			Options:                  []*discordgo.ApplicationCommandOption{containerOpt},
		},
	}
}

// registerCommands publica os comandos com UM PUT (bulk overwrite), em vez dos
// 9 ApplicationCommandCreate sequenciais de antes. Se GuildID estiver setado,
// registra no servidor (efeito imediato); caso contrário, registra globalmente
// (pode levar até ~1h para propagar).
//
// Motivo medido em produção (25/11/2026): o boot gastava ~21s no laço — "host
// remoto master OK" às 03:02:56Z e "9 slash commands registrados" às 03:03:17Z,
// e o mesmo intervalo no restart manual das 23:46Z. São 21s em que o painel e o
// push do Kuma ainda não começaram, porque dashboard.start() só vem depois em
// Start(). E o laço não era atômico: um 5xx no 6º Create deixava o escopo com 5
// comandos publicados e devolvia erro de Start() → log.Fatalf em cmd/bot →
// restart, repetindo o estado parcial. O PUT é atômico: ou os 9 entram, ou
// nenhum. O shutdown já tinha virado 1 PUT em 24/11 (unregisterCommands abaixo,
// 22s → 1,4s medidos); o boot ficou com o laço antigo, daí a assimetria.
//
// MUDANÇA DE SEMÂNTICA (a mesma do unregisterCommands): o PUT substitui TODA a
// lista de comandos deste app no escopo, então comando remanescente de escopo
// antigo — que hoje cai no `default` de handleCommand — desaparece. Isso
// RESTRINGE a superfície, não a amplia. A trava de visibilidade não muda:
// commandDefs() segue com DefaultMemberPermissions = &noPerm nos 9, e é
// justamente o corpo do PUT que o teste novo passou a afirmar.
func (b *Bot) registerCommands() error {
	guild := b.cfg.GuildID
	// Zerado ANTES da chamada: se o PUT falhar, o guard do unregisterCommands
	// (len == 0) não toca o Discord no shutdown — nada foi publicado por este
	// processo, logo não há o que apagar.
	b.registered = nil
	created, err := b.session.ApplicationCommandBulkOverwrite(b.session.State.User.ID, guild, commandDefs())
	if err != nil {
		return err
	}
	b.registered = created
	scope := "globalmente"
	if guild != "" {
		scope = "no servidor " + guild
	}
	log.Printf("%d slash commands registrados %s", len(b.registered), scope)
	return nil
}

// unregisterCommands limpa os comandos do escopo no shutdown, com UM PUT em vez
// dos 9 DELETE sequenciais de antes. Motivo medido em producao (23/11/2026): o
// `docker stop` levou 22s de um StopTimeout de 30s, com os 9 DELETE em serie
// (cada um uma ida a REST, sujeita ao rate limit de rota do Discord) como
// suspeito dominante; o boot da mesma manha gastou 21s nos 9 Create. Sobravam
// 8s com o Discord SAUDAVEL — um 429/5xx no laco estoura o orcamento, o processo
// leva SIGKILL e nem session.Close() nem o Close() dos hosts rodam.
//
// MUDANCA DE SEMANTICA: o PUT com lista vazia apaga TODOS os comandos deste app
// no escopo (guild, ou global se GuildID vazio), nao so os 9 que ESTE boot
// registrou. Isso tambem limpa comando remanescente de escopo antigo — o que
// hoje cai no `default` de handleCommand. So seria problema se outra instancia
// do MESMO app registrasse comandos no mesmo escopo (ex.: bot de dev com o
// token de producao), o que nao existe no compose nem no codigo.
func (b *Bot) unregisterCommands() {
	if len(b.registered) == 0 {
		return // boot nao registrou nada: nao tocar no Discord
	}
	// Slice VAZIA e nao-nil de proposito: `nil` serializa como `null` no corpo
	// do PUT, e o Discord rejeita em vez de limpar.
	if _, err := b.session.ApplicationCommandBulkOverwrite(b.session.State.User.ID, b.cfg.GuildID, []*discordgo.ApplicationCommand{}); err != nil {
		log.Printf("erro ao remover comandos: %v", err)
	}
}

// onInteraction roteia interações (comandos e autocomplete).
func (b *Bot) onInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	switch i.Type {
	case discordgo.InteractionApplicationCommand:
		if !b.isOwner(i) {
			b.logDenied(i)
			b.replyEphemeral(i, "⛔ Você não tem permissão para usar este bot.")
			return
		}
		b.handleCommand(i)
	case discordgo.InteractionApplicationCommandAutocomplete:
		if !b.isOwner(i) {
			b.logDenied(i)
			return
		}
		b.handleAutocomplete(i)
	case discordgo.InteractionMessageComponent:
		if !b.isOwner(i) {
			b.logDenied(i)
			b.replyEphemeral(i, "⛔ Você não tem permissão para usar este bot.")
			return
		}
		b.onComponent(i)
	case discordgo.InteractionModalSubmit:
		if !b.isOwner(i) {
			b.logDenied(i)
			return
		}
		b.handleModal(i)
	}
}

// handleCommand executa o comando aplicável.
func (b *Bot) handleCommand(i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()
	switch data.Name {
	case "status":
		b.cmdStatus(i)
	case "dashboard":
		b.cmdDashboard(i)
	case "start", "stop", "restart", "pause", "unpause":
		b.cmdContainerAction(i, data.Name)
	case "logs":
		b.cmdLogs(i)
	case "exec":
		b.cmdExec(i)
	default:
		// Nome fora dos 9 de commandDefs só chega aqui via registro remanescente
		// de escopo antigo (guild trocada, ou período sem GuildID = registro
		// global) ou refactor futuro que tire um comando do commandDefs sem
		// desregistrar no Discord — desde 24/11/2026 unregisterCommands limpa o
		// escopo INTEIRO num PUT, então sobra só o registro feito em OUTRO escopo
		// (ex.: global, quando hoje se registra por guild), que este shutdown não
		// alcança. Antes deste default a função retornava em silêncio: o dono
		// via "This interaction failed" sem log nem auditoria, sem rastro para
		// diagnosticar. Fail-closed, mesmo padrão do default de handleAction
		// (components.go): responde para o clique não sumir, registra com %q e
		// teto (padrão do logDenied) e NÃO ecoa data.Name no Content — texto
		// vindo do cliente não volta para o canal.
		log.Printf("comando desconhecido: %q", truncate(data.Name, 32))
		b.replyEphemeral(i, "❌ Comando desconhecido.")
	}
}

// cmdStatus responde com o embed do dashboard.
func (b *Bot) cmdStatus(i *discordgo.InteractionCreate) {
	// Coleta de stats pode levar ~1s: adia a resposta para não estourar o
	// timeout de 3s do Discord.
	if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}); err != nil {
		log.Printf("defer status: %s", errSafe(i, err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	embeds := b.dashboardEmbeds(ctx)

	if _, err := b.session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Embeds: &embeds,
	}); err != nil {
		log.Printf("edit status: %s", errSafe(i, err))
	}
}

// cmdDashboard fixa o painel persistente no canal onde o comando foi usado.
func (b *Bot) cmdDashboard(i *discordgo.InteractionCreate) {
	// Defere JÁ, pelo mesmo motivo do cmdStatus logo acima: moveTo() renderiza
	// de forma síncrona, e o render monta os embeds de TODOS os hosts —
	// inclusive o master remoto, cujo `ssh docker system dial-stdio` passa
	// fácil dos 3s que o Discord dá pra resposta inicial. Sem o defer o
	// usuário via "This interaction failed" mesmo com o painel sendo fixado.
	if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		log.Printf("defer dashboard: %s", errSafe(i, err))
		return
	}

	if !b.dashboard.moveTo(i.ChannelID) {
		b.editResponse(i, "⚠️ Não consegui publicar o painel neste canal — confira as permissões do bot (Enviar Mensagens / Inserir Links). Detalhe no log.")
		return
	}
	b.editResponse(i, "✅ Painel fixado neste canal. Atualiza a cada "+b.cfg.RefreshInterval.String()+".")
}

// cmdContainerAction executa start/stop/restart/pause/unpause no container.
func (b *Bot) cmdContainerAction(i *discordgo.InteractionCreate, verb string) {
	// Defere JA, pelo mesmo motivo documentado em handleConfirm
	// (components.go): stop/restart podem segurar ate SHUTDOWN_TIMEOUT e
	// estourar a janela de 3s do Discord, que entao mostra "This interaction
	// failed" mesmo com a acao concluindo com sucesso. O fix de 13/07 cobriu o
	// fluxo do botao; este caminho (slash sem confirmacao) tinha ficado de fora.
	if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		log.Printf("defer %s: %s", verb, errSafe(i, err))
		return
	}

	hostKey, name := parseTarget(optString(i, "container"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res := b.runActionAudited(ctx, i, hostKey, verb, name)
	if err := b.editResponse(i, res); err != nil {
		log.Printf("ação %s %q: %s", verb, name, errSafe(i, err))
	}
}

// handleAutocomplete devolve containers (de todos os hosts) que casam com o
// texto digitado. O valor é "hostKey:container"; o rótulo mostra o host.
//
// Distribui as 25 vagas do Discord em duas passadas, igual a
// buildSelectOptions (components.go): a 1ª garante uma cota justa
// (maxSelectOptions/len(hosts)) por host, a 2ª preenche as sobras na ordem
// original. Sem isso, um host com muitos containers esgota o teto sozinho e
// hosts remotos (menos containers) somem do autocomplete -- medido em
// produção: host local com 22 containers contra o teto de 25 já deixava só 3
// vagas para os demais hosts.
func (b *Bot) handleAutocomplete(i *discordgo.InteractionCreate) {
	typed := strings.ToLower(optString(i, "container"))
	multiHost := len(b.hosts) > 1

	if len(b.hosts) == 0 {
		_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionApplicationCommandAutocompleteResult,
			Data: &discordgo.InteractionResponseData{Choices: []*discordgo.ApplicationCommandOptionChoice{}},
		})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// 1a passada: nomes de cada host que casam com o filtro, ANTES de
	// qualquer teto -- erro de Names() vira fatia vazia (mesmo critério que
	// o `continue` de antes já usava).
	matched := make([][]string, len(b.hosts))
	for hi, host := range b.hosts {
		names, err := host.Names(ctx)
		if err != nil {
			continue
		}
		for _, n := range names {
			if typed != "" && !strings.Contains(strings.ToLower(n), typed) && !strings.Contains(strings.ToLower(host.Label), typed) {
				continue
			}
			matched[hi] = append(matched[hi], n)
		}
	}

	toChoice := func(hi int, n string) *discordgo.ApplicationCommandOptionChoice {
		v := target(b.hosts[hi].Key, n)
		// O Discord limita `value` de choice a 100 caracteres e rejeita a
		// RESPOSTA INTEIRA se um item passar. Aqui NÃO truncamos (mesma política
		// de buildSelectOptions): value truncado é um ALVO DIFERENTE, e esta
		// string vai direto para /stop, /restart e /exec. A opção `container`
		// é texto livre (Autocomplete não restringe valor), então o container
		// omitido continua alcançável digitando "hostKey:nome" à mão.
		if len([]rune(v)) > 100 {
			return nil
		}
		label := n
		if multiHost {
			label = n + " (" + b.hosts[hi].Label + ")"
		}
		return &discordgo.ApplicationCommandOptionChoice{
			Name:  truncate(label, 100),
			Value: v,
		}
	}

	quota := 25 / len(b.hosts)
	taken := make([]int, len(b.hosts))   // quantidade ADICIONADA por host (governa a cota)
	visited := make([]int, len(b.hosts)) // quantidade AVALIADA na passada 1 (governa onde a 2ª retoma)
	choices := make([]*discordgo.ApplicationCommandOptionChoice, 0, 25)

	// passada 1 (cota): garante espaço para cada host.
	for hi := range b.hosts {
		for _, n := range matched[hi] {
			if taken[hi] >= quota || len(choices) >= 25 {
				break
			}
			visited[hi]++
			if c := toChoice(hi, n); c != nil {
				choices = append(choices, c)
				taken[hi]++
			}
		}
	}

	// passada 2 (sobras): preenche o resto na ordem original dos hosts, a
	// partir de onde a passada 1 PAROU (visited), não de quantos itens ela
	// ADICIONOU (taken) -- os dois divergem quando um nome é omitido por
	// estourar o teto de 100 do Value, e usar taken aqui reprocessaria ou
	// pularia itens da passada 1.
	for hi := range b.hosts {
		if len(choices) >= 25 {
			break
		}
		for _, n := range matched[hi][visited[hi]:] {
			if len(choices) >= 25 {
				break
			}
			if c := toChoice(hi, n); c != nil {
				choices = append(choices, c)
			}
		}
	}

	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices},
	})
}

// optString extrai uma opção string da interação (comando ou autocomplete).
func optString(i *discordgo.InteractionCreate, name string) string {
	for _, opt := range i.ApplicationCommandData().Options {
		if opt.Name == name {
			return opt.StringValue()
		}
	}
	return ""
}

// replyEphemeral responde uma mensagem visível só para quem interagiu.
func (b *Bot) replyEphemeral(i *discordgo.InteractionCreate, msg string) {
	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: msg,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}
