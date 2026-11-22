package discord

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

// maxBlock deixa margem sob o limite de 2000 caracteres de uma mensagem.
const maxBlock = 1850

// maxMessage é o teto real do campo content de uma mensagem do Discord.
// Estourar devolve 400 no PATCH de InteractionResponseEdit.
const maxMessage = 2000

// execTimeout é var (não const) só para o teste poder encurtar o prazo do
// /exec sem esperar 60s de verdade — mesmo padrão do confirmTimeout.
var execTimeout = 60 * time.Second

// execCerca é o custo em BYTES do envelope que codeBlockMax acrescenta à
// saída: "```\n"(4) + "…(truncado)\n"(14, o "…" ocupa 3 bytes) + "\n```"(4),
// no pior caso (bloco truncado). Usada pelos dois sítios que descontam o
// cabeçalho do teto de 2000 antes de chamar codeBlockMax — execBody (ramo de
// sucesso) e a saída parcial do ramo de erro em handleModal.
const execCerca = 22

// maxAttach deixa margem sob o teto de upload de bot/webhook (~8 MiB desde
// jan/2025). Sem isso, /logs com janela grande estoura o limite e a
// interação fica presa em "thinking..." (medido: 24h de dsbot-socket-proxy
// já passam de 8.5 MiB).
const maxAttach = 7 << 20

// maxCustomID é o teto do Discord para custom_id de componente/modal (100
// caracteres). O CustomID do modal de /exec ("exec:"+hostKey+":"+name) é
// texto livre — hostKey e name não têm MaxLength — e acima do teto o Discord
// recusa a abertura do modal com um 400 silencioso.
const maxCustomID = 100

// tailBytes mantém só os últimos max bytes de s, avançando o corte até a
// próxima quebra de linha para nunca partir uma linha (ou rune multi-byte)
// ao meio.
func tailBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := len(s) - max
	if idx := strings.IndexByte(s[cut:], '\n'); idx >= 0 {
		cut += idx + 1
	} else {
		// Log de uma linha só (JSON despejado, barra de progresso com \r): sem
		// \n à frente para alinhar o corte, ele pode cair no meio de um rune
		// multi-byte e o anexo sai com UTF-8 inválido. Avança até o próximo
		// início de rune. Medido antes do fix: 60 de 350 posições de corte
		// produziam saída inválida em log acentuado sem quebra de linha.
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
	}
	return "…(truncado: mostrando os últimos bytes do log)\n" + s[cut:]
}

// codeBlock envolve a saída num bloco de código, mantendo o FINAL quando excede
// (as últimas linhas costumam ser as mais relevantes em logs/exec).
func codeBlock(s string) string { return codeBlockMax(s, maxBlock) }

// codeBlockMax é codeBlock com o teto de truncamento parametrizado — usada
// pelo /exec para encolher o bloco na medida exata que sobra depois do
// cabeçalho (ver execBody), em vez do maxBlock fixo que presume Content vazio
// antes do bloco.
func codeBlockMax(s string, max int) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		s = "(sem saída)"
	}
	if len(s) > max {
		s = "…(truncado)\n" + s[len(s)-max:]
	}
	// O conteúdo é stdout de um container (não texto do owner) e vai em
	// Content, onde o Discord parseia markdown. Sem isto, um log com ``` fecha
	// a cerca cedo e o resto vira markdown solto no canal — mesmo vetor
	// fechado no audit() em 25/08, aqui sem o controle do texto de origem.
	s = strings.ReplaceAll(s, "`", "'")
	return "```\n" + s + "\n```"
}

// ---- /logs ----

// cmdLogs busca os logs e responde efêmero; se a saída for grande, anexa .log.
func (b *Bot) cmdLogs(i *discordgo.InteractionCreate) {
	hostKey, name := parseTarget(optString(i, "container"))
	host := b.hostByKey(hostKey)
	mins := int(optInt(i, "minutes"))
	if mins <= 0 || mins > 1440 {
		mins = 30
	}

	// README promete "every action is logged" (who, what, host, container,
	// result) — ler o log de um container pode expor segredo que outro
	// processo gravou em stderr, e este era o único handler da superfície
	// perigosa sem rastro no canal de auditoria. defer garante que TODO
	// caminho de saída (host desconhecido, erro, sucesso) audita.
	hostLabel := hostKey
	if host != nil {
		hostLabel = host.Label
	}
	janela := strconv.Itoa(mins) + " min"
	result := "❌ Host desconhecido."
	defer func() {
		b.audit(auditEntry{actor: actorName(i), action: "logs", host: hostLabel, target: name, detail: janela, result: result})
	}()

	// Sem flag efêmera: assim o anexo de arquivo (para logs grandes) funciona.
	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	})
	if host == nil {
		b.editResponse(i, "❌ Host desconhecido.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	out, err := host.Logs(ctx, name, time.Duration(mins)*time.Minute)
	if err != nil {
		// Mesmo teto do /exec (ver handleModal): um erro de ssh remoto carrega
		// o argv + "stderr=" no FIM, e sem truncateMiddle o Content estourava
		// os 2000 do Discord (400, operador sem resposta) e o audit() cortava
		// a causa pelo PREFIXO.
		causa := truncateMiddle(err.Error(), 200, 700)
		result = "⚠️ erro: " + causa
		if perr := b.editResponse(i, "⚠️ Erro ao ler logs de `"+truncate(name, 100)+"`: "+causa); perr != nil {
			log.Printf("/logs %q: %s", name, errSafe(i, perr))
			result = "⚠️ erro: " + causa + " (resposta não publicada: " + truncate(errSafe(i, perr), 80) + ")"
		}
		return
	}
	if strings.TrimSpace(out) == "" {
		out = "(sem saída)"
	}

	header := "📜 **" + name + "** — últimos " + strconv.Itoa(mins) + " min"
	if len(out) <= maxBlock {
		if err := b.editResponse(i, header+":\n"+codeBlock(out)); err != nil {
			// %q no name: ele vem de opção com Autocomplete, que NÃO restringe o
			// valor enviado — um nome com \n forja uma linha de log inteira.
			log.Printf("/logs %q: %s", name, errSafe(i, err))
			result = "⚠️ publicação falhou: " + errSafe(i, err)
			return
		}
		result = "✅ publicado no canal (inline)"
		return
	}

	out = tailBytes(out, maxAttach)
	content := header + " (anexo):"
	if _, err := b.session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &content,
		Files: []*discordgo.File{{
			Name:        name + ".log",
			ContentType: "text/plain",
			Reader:      strings.NewReader(out),
		}},
	}); err != nil {
		log.Printf("anexo /logs %q: %s", name, errSafe(i, err))
		result = "⚠️ anexo falhou: " + errSafe(i, err)
		b.editResponse(i, header+" — falha ao enviar o anexo, tente uma janela menor de minutos.")
		return
	}
	result = "✅ publicado no canal (anexo .log)"
}

// showLogsEphemeral atende o botão "Logs" do painel: espiada rápida (efêmera)
// dos últimos 30 min.
func (b *Bot) showLogsEphemeral(i *discordgo.InteractionCreate, hostKey, name string) {
	host := b.hostByKey(hostKey)
	hostLabel := hostKey
	if host != nil {
		hostLabel = host.Label
	}
	// Mesmo motivo do cmdLogs: leitura efêmera também é leitura, e a distinção
	// "efêmero" vs "publicado no canal" no Resultado é o que diz ao revisor se
	// o conteúdo saiu do escopo privado do clique.
	result := "❌ Host desconhecido."
	defer func() {
		b.audit(auditEntry{actor: actorName(i), action: "logs", host: hostLabel, target: name, detail: "30 min", result: result})
	}()

	_ = b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	})
	if host == nil {
		b.editResponse(i, "❌ Host desconhecido.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := host.Logs(ctx, name, 30*time.Minute)
	if err != nil {
		causa := truncateMiddle(err.Error(), 200, 700)
		result = "⚠️ erro: " + causa
		if perr := b.editResponse(i, "⚠️ Erro ao ler logs de `"+truncate(name, 100)+"`: "+causa); perr != nil {
			log.Printf("botão logs %q: %s", name, errSafe(i, perr))
			result = "⚠️ erro: " + causa + " (resposta não publicada: " + truncate(errSafe(i, perr), 80) + ")"
		}
		return
	}
	if err := b.editResponse(i, "📜 **"+name+"** (últimos 30 min):\n"+codeBlock(out)); err != nil {
		log.Printf("botão logs %q: %s", name, errSafe(i, err))
		result = "⚠️ publicação falhou: " + errSafe(i, err)
		return
	}
	result = "✅ efêmero (inline)"
}

// ---- /exec (modal) ----

// cmdExec abre um modal para o usuário digitar o comando a executar.
func (b *Bot) cmdExec(i *discordgo.InteractionCreate) {
	hostKey, name := parseTarget(optString(i, "container"))
	cid := "exec:" + target(hostKey, name)
	// Recusa, não trunca: truncar o CustomID mudaria o ALVO do exec (o mesmo
	// raciocínio já aplicado ao Value do select — ver buildSelectOptions).
	if len([]rune(cid)) > maxCustomID {
		b.replyEphemeral(i, "❌ Alvo longo demais para o /exec (máximo "+strconv.Itoa(maxCustomID)+" caracteres). Use o nome exato do container.")
		return
	}
	if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: cid,
			Title:    truncate("Exec: "+name, 45),
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					discordgo.TextInput{
						CustomID:    "cmd",
						Label:       "Comando (executado via sh -c)",
						Style:       discordgo.TextInputParagraph,
						Placeholder: "ls -la /",
						Required:    true,
						MaxLength:   400,
					},
				}},
			},
		},
	}); err != nil {
		log.Printf("exec modal %q: %s", name, errSafe(i, err))
	}
}

// handleModal processa a submissão do modal de exec.
func (b *Bot) handleModal(i *discordgo.InteractionCreate) {
	data := i.ModalSubmitData()
	if !strings.HasPrefix(data.CustomID, "exec:") {
		return
	}
	hostKey, name := parseTarget(strings.TrimPrefix(data.CustomID, "exec:"))
	host := b.hostByKey(hostKey)
	cmd := strings.TrimSpace(modalValue(data, "cmd"))
	if cmd == "" {
		b.replyEphemeral(i, "Comando vazio.")
		return
	}
	if host == nil {
		b.replyEphemeral(i, "❌ Host desconhecido.")
		return
	}

	// Allow-list opcional: se configurada, restringe o exec (Fase 5).
	if reason, ok := b.execAllowed(cmd); !ok {
		b.replyEphemeral(i, "⛔ Comando bloqueado: "+reason)
		b.audit(auditEntry{actor: actorName(i), action: "exec", host: host.Label, target: name, detail: cmd, result: "⛔ bloqueado: " + reason})
		return
	}
	if !b.limiter.Allow() {
		b.replyEphemeral(i, "⏳ Muitas ações em pouco tempo — aguarde alguns segundos.")
		b.auditRefusal(auditEntry{actor: actorName(i), action: "exec", host: host.Label, target: name})
		return
	}

	// Fail-closed (ciclo 20/11/2026, decisão D1): se o defer falha, o operador
	// vê "Esta interação falhou" e não tem canal para receber a saída — rodar
	// o comando assim é executar às cegas, e o reflexo natural é repetir o
	// /exec (2ª execução). O comando só roda com o canal de resposta vivo. Um
	// erro ambíguo (o Discord aceitou mas a resposta se perdeu) cai no lado
	// seguro: nada roda e o operador vê "pensando..." sem saída.
	if err := b.session.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		// errSafe obrigatório: o *url.Error de transporte imprime a URL do
		// callback, que carrega o token da interação.
		log.Printf("/exec %q: defer falhou, comando NAO executado: %s", name, errSafe(i, err))
		b.audit(auditEntry{actor: actorName(i), action: "exec", host: host.Label, target: name, detail: cmd, result: "⛔ não executado: resposta ao Discord falhou (" + errSafe(i, err) + ")"})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
	defer cancel()
	out, exitCode, err := host.Exec(ctx, name, cmd)

	var result, body string
	switch {
	case err != nil:
		// Teto no erro: o ramo de sucesso já respeita os 2000 do Discord via
		// execBody; aqui um erro de ssh (argv + stderr= no FIM) estourava o
		// Content (400, operador sem resposta) e o audit() cortava a causa
		// pelo prefixo. truncateMiddle preserva o fim — mesma razão de
		// embed.go:34.
		emsg := truncateMiddle(err.Error(), 200, 700)
		result = "⚠️ erro: " + emsg
		body = "⚠️ Erro no exec em `" + name + "`: " + emsg
		// dockerx/ops.go (execOutput) é o ÚNICO retorno de Exec com out != ""
		// e err != nil: o stream do attach quebrou NO MEIO (reset de TCP no
		// proxy, ssh do master caindo, frame Systemerr do daemon). Nesse caso
		// o comando JÁ RODOU no container, e descartar a saída parcial faz o
		// operador repetir um exec já executado. Mesma conta conservadora em
		// bytes de execBody: só o bloco encolhe, e se o erro já ocupou quase
		// todo o teto a saída fica de fora (comportamento de antes).
		if out != "" {
			head := body + "\nSaída recebida antes do erro:\n"
			if budget := maxMessage - len(head) - execCerca; budget >= 100 {
				if budget > maxBlock {
					budget = maxBlock
				}
				body = head + codeBlockMax(out, budget)
			}
		}
	case exitCode > 0:
		result = fmt.Sprintf("❌ exit code %d", exitCode)
		body = execBody(cmd, name, out)
	case exitCode < 0 && ctx.Err() != nil:
		// O corte pelo prazo (dockerx/ops.go: att.Close no ctx.Done) devolve
		// -1 igual às outras duas causas de "desconhecido" (inspect que falhou,
		// exec ainda Running), e a auditoria gravava a MESMA frase para as
		// três. É justamente o caso que mais interessa num incidente: a API do
		// Docker não tem kill de exec, então o processo pode seguir rodando no
		// container depois do corte (ping, tail -f, script travado) e a trilha
		// forense precisa dizer isso — a resposta efêmera que avisa é descartada
		// pelo Discord. ctx.Err() distingue o corte das outras duas: o cancel
		// está em defer, logo só a expiração do prazo preenche o erro aqui.
		result = fmt.Sprintf("⚠️ interrompido no prazo de %s: o processo pode seguir rodando no container", execTimeout)
		body = execBody(cmd, name, out)
	case exitCode < 0:
		result = "⚠️ executado, exit code não confirmado"
		body = execBody(cmd, name, out)
	default:
		result = "✅ executado"
		body = execBody(cmd, name, out)
	}
	if err := b.editResponse(i, body); err != nil {
		// Achado do enxame, 28/09/2026: os 3 editResponse acima descartavam o
		// erro e a auditoria gravava "✅ executado" mesmo quando a resposta
		// nunca chegou ao operador — o comando JÁ RODOU no container, então o
		// aviso vai como PREFIXO ⚠️ (nunca sufixo de "✅ executado", que manteria
		// o embed verde e a saída perdida — regra de cor invertida do audit()).
		log.Printf("/exec %q: %s", name, errSafe(i, err))
		result = "⚠️ saída não publicada (" + errSafe(i, err) + ") — exec terminou com: " + result
	}
	b.audit(auditEntry{actor: actorName(i), action: "exec", host: host.Label, target: name, detail: cmd, result: result})
}

// execBody monta cabeçalho + bloco de saída do /exec sob o teto de 2000
// caracteres de uma mensagem do Discord. Só o BLOCO encolhe — o cabeçalho diz
// qual comando rodou em qual container, e é o que impede o operador de
// repetir um exec já executado. budget é calculado em BYTES (runes <= bytes,
// logo conservador: no pior caso trunca um pouco mais do que o estritamente
// necessário, nunca menos).
func execBody(cmd, name, out string) string {
	header := "`$ " + truncate(cmd, 120) + "` em **" + name + "**:\n"
	budget := maxMessage - len(header) - execCerca
	if budget > maxBlock {
		budget = maxBlock
	}
	if budget < 0 {
		budget = 0
	}
	return header + codeBlockMax(out, budget)
}

// execAllowed aplica a EXEC_ALLOWLIST. Vazia = tudo permitido. Quando ativa,
// bloqueia encadeamento/metacaracteres de shell e exige que o primeiro token do
// comando esteja na lista. É um guardrail (não um sandbox).
func (b *Bot) execAllowed(cmd string) (string, bool) {
	if len(b.cfg.ExecAllowlist) == 0 {
		return "", true
	}
	if strings.ContainsAny(cmd, ";&|`$><\n") {
		return "encadeamento/metacaracteres não são permitidos com a allow-list ativa", false
	}
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return "comando vazio", false
	}
	for _, allowed := range b.cfg.ExecAllowlist {
		if fields[0] == allowed {
			return "", true
		}
	}
	return "`" + fields[0] + "` não está na allow-list", false
}

// modalValue extrai o valor de um TextInput da submissão do modal.
func modalValue(data discordgo.ModalSubmitInteractionData, id string) string {
	for _, row := range data.Components {
		ar, ok := row.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, comp := range ar.Components {
			if ti, ok := comp.(*discordgo.TextInput); ok && ti.CustomID == id {
				return ti.Value
			}
		}
	}
	return ""
}

// errSafe remove o token da interação do texto do erro: o discordgo carrega
// o token na URL do endpoint (webhooks/<app>/<token>/messages/@original) e o
// *url.Error de falha de rede/timeout imprime a URL inteira — medido em
// discordgo v0.29.0 (restapi.go:235 devolve o erro do Client.Do cru, sem
// retentativa). Sem isso, uma credencial de 15 min que permite postar como o
// bot (os endpoints webhooks/<app>/<token> não pedem Authorization) cai no
// canal de auditoria e no stdout do container. Um 403 vem como *RESTError e
// não vaza, mas a falha de transporte acontece ANTES disso — e é disparável
// pelo usuário: o Client do discordgo tem Timeout de 20s por padrão e um
// /logs minutes:1440 num container verboso estoura exatamente aqui.
// Achado do painel AppSec na drenagem de 12/09/2026.
func errSafe(i *discordgo.InteractionCreate, err error) string {
	msg := err.Error()
	if i != nil && i.Interaction != nil && i.Interaction.Token != "" {
		msg = strings.ReplaceAll(msg, i.Interaction.Token, "<token-redigido>")
	}
	return msg
}

// editResponse edita a resposta (deferred) da interação com um texto.
func (b *Bot) editResponse(i *discordgo.InteractionCreate, content string) error {
	_, err := b.session.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &content,
		// Parse vazio = nenhuma menção permitida. Sem isto a cerca de
		// codeBlock protege só a FORMATAÇÃO — o Discord ainda dispararia
		// @everyone/@role a partir do Content cru de um log de container.
		AllowedMentions: &discordgo.MessageAllowedMentions{
			Parse: []discordgo.AllowedMentionType{},
		},
	})
	return err
}

// optInt lê uma opção inteira da interação de comando.
func optInt(i *discordgo.InteractionCreate, name string) int64 {
	for _, opt := range i.ApplicationCommandData().Options {
		if opt.Name == name {
			return opt.IntValue()
		}
	}
	return 0
}
