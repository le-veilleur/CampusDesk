package main

import (
	"bufio"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed public
var publicFS embed.FS

const (
	maxCaracteres = 1000
	delaiServeur  = 25 * time.Second // une seule échéance pour la recherche ET la génération, sous les 30 s du navigateur
	urlOpenRouter = "https://openrouter.ai/api/v1"
)

var (
	passagesFixes  = []string{"AUTH-01", "AUTH-02"} // version du jour 2 (RAG=off)
	errIndexAbsent = errors.New("index.json absent : lancez go run . indexer")
)

// Sortie est la réponse JSON de POST /api/question.
type Sortie struct {
	Reponse          string       `json:"reponse"`
	Prompt           string       `json:"prompt"`
	Modele           string       `json:"modele"`    // modèle qui a réellement répondu, tel que le rapporte OpenRouter
	ModeleEmb        string       `json:"modeleEmb"` // modèle d'embeddings de l'index qui a servi à chercher (vide avec RAG=off)
	Passages         []PassageRep `json:"passages"`
	SourcesCitees    []string     `json:"sourcesCitees"`
	SourcesInvalides []string     `json:"sourcesInvalides"`
	DureeMs          int64        `json:"dureeMs"`
	PremierMs        int64        `json:"premierMs,omitempty"` // flux : délai avant le premier mot de la réponse
	Tokens           *Usage       `json:"tokens"`              // null = « non disponible »
}

type App struct {
	Client   *Client
	Index    *Index       // nil si RAG=off ou si l'index n'existe pas encore
	Fixes    []PassageRep // non nil si RAG=off
	Delai    time.Duration
	Simulate string // « erreur » ou « delai » : panne simulée pour la vérification finale
}

func main() {
	chargerEnv(".env")
	client := &Client{
		BaseURL:   cmp.Or(os.Getenv("OPENROUTER_BASE_URL"), urlOpenRouter),
		Key:       os.Getenv("OPENROUTER_API_KEY"),
		Modele:    resoudre(modelesChat, os.Getenv("OPENROUTER_MODEL"), chatParDefaut),
		ModeleEmb: resoudre(modelesEmbeddings, os.Getenv("EMBEDDING_MODEL"), embeddingsParDefaut),
		HTTP:      &http.Client{},
	}

	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "":
		err = runServeur(client)
	case "indexer":
		err = runIndexer(client)
	case "controle":
		err = runControle(client)
	case "essais":
		err = runEssais(os.Args[2:])
	default:
		err = fmt.Errorf("commande inconnue %q (indexer, controle, essais)", cmd)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// chargerEnv lit un fichier .env simple (CLE=valeur) sans écraser les variables déjà définies.
func chargerEnv(chemin string) {
	f, err := os.Open(chemin)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		ligne := strings.TrimPrefix(strings.TrimSpace(sc.Text()), "export ")
		cle, valeur, ok := strings.Cut(ligne, "=")
		if !ok || strings.HasPrefix(ligne, "#") {
			continue
		}
		cle, valeur = strings.TrimSpace(cle), strings.TrimSpace(valeur)
		// Une seule paire de guillemets entourants est retirée : une valeur qui finit par ' ou " reste intacte.
		if n := len(valeur); n >= 2 && (valeur[0] == '"' || valeur[0] == '\'') && valeur[n-1] == valeur[0] {
			valeur = valeur[1 : n-1]
		}
		if _, defini := os.LookupEnv(cle); !defini {
			os.Setenv(cle, valeur)
		}
	}
}

// runControle vérifie l'accès à l'API : doit afficher « Bonjour ».
func runControle(c *Client) error {
	if !c.pret() {
		return errors.New("renseignez OPENROUTER_API_KEY dans .env")
	}
	ctx, annuler := context.WithTimeout(context.Background(), 30*time.Second)
	defer annuler()
	s, err := c.Chat(ctx, "", "Réponds uniquement par le mot Bonjour.", nil)
	fmt.Println(s.Reponse)
	return err
}

func runServeur(c *Client) error {
	app := &App{Client: c, Delai: delaiServeur, Simulate: os.Getenv("SIMULATE")}
	if os.Getenv("RAG") == "off" {
		corpus, err := chargerCorpus()
		if err != nil {
			return err
		}
		for _, p := range corpus {
			if slices.Contains(passagesFixes, p.ID) {
				app.Fixes = append(app.Fixes, p.rep())
			}
		}
		if len(app.Fixes) == 0 { // sinon on retomberait en silence sur « index absent »
			return fmt.Errorf("RAG=off : %s introuvables dans %s", strings.Join(passagesFixes, ", "), cheminCorpus)
		}
	} else {
		var err error
		if app.Index, err = chargerIndex(c.ModeleEmb); err != nil {
			return err
		}
	}
	switch {
	case app.Fixes != nil:
		log.Printf("RAG=off : %d passages fixes envoyés à chaque question", len(app.Fixes))
	case app.Index != nil:
		log.Printf("index chargé : %d passages, embeddings %s, %d passages envoyés par question", len(app.Index.Passages), app.Index.Modele, passagesRenvoyes)
	}
	if app.Simulate != "" {
		log.Printf("ATTENTION : panne simulée (SIMULATE=%s)", app.Simulate)
	}
	if !c.pret() {
		log.Print("ATTENTION : OPENROUTER_API_KEY manquant (voir .env.example) : les questions échoueront")
	} else {
		go c.Prechauffer()
	}
	if app.Fixes == nil && app.Index == nil {
		log.Print("ATTENTION : index.json absent, lancez go run . indexer puis relancez le serveur")
	}
	port := cmp.Or(os.Getenv("PORT"), "3000")
	// Local par défaut : l'endpoint dépense des crédits et n'a pas d'authentification (HOST=0.0.0.0 pour l'ouvrir).
	// shortcut: pas de limitation de débit, à ajouter avant tout usage hors poste local.
	srv := &http.Server{
		Addr:              net.JoinHostPort(cmp.Or(os.Getenv("HOST"), "127.0.0.1"), port),
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("http://localhost:%s (chat : %s, embeddings : %s)", port, c.Modele, c.ModeleEmb)
	return srv.ListenAndServe()
}

func (a *App) routes() http.Handler {
	pub, _ := fs.Sub(publicFS, "public")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(pub))
	mux.HandleFunc("POST /api/question", a.question)
	return mux
}

func ecrireJSON(w http.ResponseWriter, statut int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statut)
	json.NewEncoder(w).Encode(v)
}

func ecrireErreur(w http.ResponseWriter, statut int, message string, duree time.Duration) {
	log.Printf("refus %d : %s", statut, message)
	ecrireJSON(w, statut, map[string]any{"erreur": message, "dureeMs": duree.Milliseconds()})
}

// validerQuestion ne laisse passer que du texte non vide de 1 000 caractères au plus, après nettoyage.
func validerQuestion(v any) (string, string) {
	s, ok := v.(string)
	if !ok {
		return "", "La question doit être du texte."
	}
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", "La question est vide."
	case utf8.RuneCountInString(s) > maxCaracteres:
		return "", fmt.Sprintf("La question dépasse %d caractères.", maxCaracteres)
	}
	return s, ""
}

func (a *App) question(w http.ResponseWriter, r *http.Request) {
	// Refuse les POST « simples » d'une page tierce (text/plain, formulaires) qui dépenseraient des crédits.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		ecrireErreur(w, http.StatusUnsupportedMediaType, "Content-Type application/json requis.", 0)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 20<<10)
	// any : on veut refuser un type autre que du texte avec un message clair, pas une erreur de décodage.
	var corps struct {
		Question any  `json:"question"`
		Prompt   any  `json:"prompt"`
		Flux     bool `json:"flux"` // true : réponse en événements SSE (passages, texte au fil de l'eau, fin)
	}
	if err := json.NewDecoder(r.Body).Decode(&corps); err != nil {
		var trop *http.MaxBytesError
		if errors.As(err, &trop) {
			ecrireErreur(w, http.StatusRequestEntityTooLarge, "Requête trop volumineuse.", 0)
		} else {
			ecrireErreur(w, http.StatusBadRequest, "JSON invalide.", 0)
		}
		return
	}
	question, msg := validerQuestion(corps.Question)
	if msg != "" {
		ecrireErreur(w, http.StatusBadRequest, msg, 0)
		return
	}
	nomPrompt := promptParDefaut
	if corps.Prompt != nil {
		nomPrompt, _ = corps.Prompt.(string) // un type non texte donne "" : prompt inconnu
	}
	systeme, ok := prompts[nomPrompt]
	if !ok {
		ecrireErreur(w, http.StatusBadRequest, "Prompt inconnu (A ou B).", 0)
		return
	}

	debut := time.Now()
	ctx, annuler := context.WithTimeout(r.Context(), a.Delai)
	defer annuler()
	var f *flux
	var h *rappels
	var premier int64
	if corps.Flux {
		f = &flux{w: w}
		h = &rappels{
			passages: func(p []PassageRep) { f.envoyer("passages", p) },
			texte: func(morceau string) {
				if premier == 0 {
					premier = max(1, time.Since(debut).Milliseconds())
				}
				f.envoyer("texte", morceau)
			},
		}
	}
	sortie, err := a.repondre(ctx, question, nomPrompt, systeme, h)
	duree := time.Since(debut)
	switch {
	case err == nil:
		sortie.DureeMs, sortie.PremierMs = duree.Milliseconds(), premier
		journaliser(question, sortie)
		if f != nil {
			f.envoyer("fin", sortie)
		} else {
			ecrireJSON(w, http.StatusOK, sortie)
		}
	case f != nil && f.ecrit && !errors.Is(err, context.Canceled): // l'en-tête 200 est déjà parti : l'erreur voyage dans le flux
		log.Printf("Erreur en cours de flux : %v", err)
		f.envoyer("erreur", map[string]any{"erreur": "La réponse a été interrompue : le service est indisponible ou le délai est dépassé."})
	case errors.Is(err, errIndexAbsent):
		ecrireErreur(w, http.StatusInternalServerError, err.Error(), duree)
	case errors.Is(err, context.DeadlineExceeded): // l'échéance partagée est dépassée
		log.Printf("Délai dépassé : %v", err)
		ecrireErreur(w, http.StatusGatewayTimeout, "Le délai de réponse est dépassé.", duree)
	case errors.Is(err, context.Canceled): // le navigateur a fermé la connexion : personne à qui répondre
		log.Printf("Requête abandonnée par le client : %v", err)
	default:
		log.Printf("Erreur API : %v", err)
		ecrireErreur(w, http.StatusBadGateway, "Le service de réponse est indisponible.", duree)
	}
}

// flux écrit des événements SSE. L'en-tête part avec le premier événement : une erreur survenue avant
// (index absent, embedding refusé) garde son vrai code HTTP.
type flux struct {
	w     http.ResponseWriter
	ecrit bool
}

func (f *flux) envoyer(evenement string, donnees any) {
	if !f.ecrit {
		f.w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		f.w.Header().Set("Cache-Control", "no-cache")
		f.ecrit = true
	}
	octets, _ := json.Marshal(donnees)
	fmt.Fprintf(f.w, "event: %s\ndata: %s\n\n", evenement, octets)
	http.NewResponseController(f.w).Flush()
}

// rappels : ce que repondre signale au fil du travail (nil = rien, réponse JSON classique).
type rappels struct {
	passages func([]PassageRep) // dès que la recherche est faite, avant la génération
	texte    func(string)       // chaque morceau de la réponse
}

// journaliser écrit dans le shell une ligne par question traitée : de quoi suivre une démo sans ouvrir le JSON.
func journaliser(question string, s *Sortie) {
	passages := make([]string, len(s.Passages))
	for i, p := range s.Passages {
		passages[i] = p.ID
		if p.Score != nil {
			passages[i] += fmt.Sprintf(" %.2f", *p.Score)
		}
	}
	tokens := "n/d"
	if s.Tokens != nil {
		tokens = fmt.Sprint(s.Tokens.TotalTokens)
	}
	if r := []rune(question); len(r) > 60 {
		question = string(r[:60]) + "…"
	}
	premier := ""
	if s.PremierMs > 0 {
		premier = fmt.Sprintf(", premier mot %d ms", s.PremierMs)
	}
	log.Printf("réponse : prompt %s, %d ms%s, modèle %s, tokens %s, passages [%s], sources %v, invalides %v, question %q",
		s.Prompt, s.DureeMs, premier, cmp.Or(s.Modele, "?"), tokens, strings.Join(passages, ", "), s.SourcesCitees, s.SourcesInvalides, question)
}

// idsConnus : tous les identifiants de passages que l'application connaît.
func (a *App) idsConnus() []string {
	var ids []string
	if a.Index != nil {
		for _, p := range a.Index.Passages {
			ids = append(ids, p.ID)
		}
	}
	for _, p := range a.Fixes {
		ids = append(ids, p.ID)
	}
	return ids
}

func (a *App) repondre(ctx context.Context, question, nomPrompt, systeme string, h *rappels) (*Sortie, error) {
	switch a.Simulate {
	case "erreur":
		return nil, errors.New("erreur simulée")
	case "delai":
		<-ctx.Done()
		return nil, ctx.Err()
	}

	passages := a.Fixes
	if passages == nil {
		if a.Index == nil {
			return nil, errIndexAbsent
		}
		var err error
		if passages, err = rechercher(ctx, a.Client, a.Index, question); err != nil {
			return nil, err
		}
	}

	if h != nil {
		h.passages(passages)
	}

	// Les passages sont séparés de la question et marqués comme données.
	blocs := make([]string, len(passages))
	for i, p := range passages {
		blocs[i] = fmt.Sprintf("[%s] %s\n%s", p.ID, p.Titre, p.Texte)
	}
	utilisateur := fmt.Sprintf("Passages :\n<<<\n%s\n>>>\n\nQuestion : %s", strings.Join(blocs, "\n\n"), question)
	var texte func(string)
	if h != nil {
		texte = h.texte
	}
	sortie, err := a.Client.Chat(ctx, systeme, utilisateur, texte)
	if err != nil {
		return nil, err
	}

	sortie.Prompt, sortie.Passages = nomPrompt, passages
	sortie.SourcesCitees, sortie.SourcesInvalides = verifierCitations(sortie.Reponse, a.idsConnus(), passages)
	if a.Index != nil {
		sortie.ModeleEmb = a.Index.Modele
	}
	return &sortie, nil
}
