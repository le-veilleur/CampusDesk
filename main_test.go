package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	cleTest       = "cle-test"
	modeleTest    = "modele-test"
	modeleEmbTest = "emb-test"
)

// fauxOpenRouter imite les deux routes utilisées. Le vecteur d'un texte est [longueur, 0, 0] :
// le cosinus ignore l'échelle, donc toute question pointe vers la direction [1, 0, 0].
type fauxOpenRouter struct {
	*httptest.Server
	mu          sync.Mutex
	dernierChat map[string]any
	embAppels   int
}

func nouveauFaux(t *testing.T, delai time.Duration, reponse string) *fauxOpenRouter {
	f := &fauxOpenRouter{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(delai):
		case <-r.Context().Done():
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+cleTest {
			http.Error(w, "clé refusée", http.StatusUnauthorized)
			return
		}
		var corps map[string]any
		json.NewDecoder(r.Body).Decode(&corps)
		switch r.URL.Path {
		case "/embeddings":
			f.mu.Lock()
			f.embAppels++
			f.mu.Unlock()
			entrees := corps["input"].([]any)
			data := make([]map[string]any, 0, len(entrees))
			for i := len(entrees) - 1; i >= 0; i-- { // ordre inversé exprès : seul "index" fait foi
				data = append(data, map[string]any{"index": i, "embedding": []float64{float64(len(entrees[i].(string))), 0, 0}})
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/chat/completions":
			f.mu.Lock()
			f.dernierChat = corps
			f.mu.Unlock()
			if corps["stream"] == true { // flux SSE : la réponse coupée en deux morceaux, puis l'usage, puis [DONE]
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
				moitie := len(reponse) / 2
				for _, morceau := range []string{reponse[:moitie], reponse[moitie:]} {
					octets, _ := json.Marshal(map[string]any{"model": "modele-reel", "choices": []any{map[string]any{"delta": map[string]any{"content": morceau}}}})
					fmt.Fprintf(w, "data: %s\n\n", octets)
					w.(http.Flusher).Flush()
				}
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\ndata: [DONE]\n\n")
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"model":   "modele-reel",
				"choices": []any{map[string]any{"message": map[string]any{"content": reponse}}},
				"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fauxOpenRouter) client() *Client {
	return &Client{BaseURL: f.URL, Key: cleTest, Modele: modeleTest, ModeleEmb: modeleEmbTest, HTTP: f.Client()}
}

// appels rend, sous verrou, le nombre d'appels d'embeddings et la température du dernier appel chat.
func (f *fauxOpenRouter) appels() (embeddings int, temperature any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.embAppels, f.dernierChat["temperature"]
}

// recu renvoie le modèle, le message système et le message utilisateur du dernier appel chat.
func (f *fauxOpenRouter) recu() (modele, systeme, utilisateur string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	msgs := f.dernierChat["messages"].([]any)
	contenu := func(i int) string { return msgs[i].(map[string]any)["content"].(string) }
	modele, _ = f.dernierChat["model"].(string)
	return modele, contenu(0), contenu(1)
}

func appDeTest(c *Client) *App {
	return &App{Client: c, Delai: 2 * time.Second, Index: &Index{Modele: modeleEmbTest, Passages: []Passage{
		{ID: "AUTH-01", Titre: "Durée du lien", Texte: "30 minutes", Vecteur: []float64{1, 0, 0}},
		{ID: "AUTH-02", Titre: "Lien invalide", Texte: "nouveau lien", Vecteur: []float64{0.9, 0.1, 0}},
		{ID: "PROFIL-01", Titre: "Profil", Texte: "page Profil", Vecteur: []float64{0.5, 0.5, 0}},
		{ID: "EXPORT-01", Titre: "Export", Texte: "CSV", Vecteur: []float64{0, 0, 1}},
	}}}
}

func poster(t *testing.T, a *App, corps string) (*http.Response, []byte) {
	t.Helper()
	srv := httptest.NewServer(a.routes())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/question", "application/json", strings.NewReader(corps))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reponse, _ := io.ReadAll(resp.Body)
	return resp, reponse
}

func TestRefuseUnPostQuiNEstPasDuJSON(t *testing.T) {
	srv := httptest.NewServer((&App{Delai: time.Second}).routes())
	defer srv.Close()
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
		resp, err := http.Post(srv.URL+"/api/question", ct, strings.NewReader(`{"question":"salut"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q : statut %d, attendu 415", ct, resp.StatusCode)
		}
	}
}

func TestValiderQuestion(t *testing.T) {
	if q, msg := validerQuestion("  salut  "); q != "salut" || msg != "" {
		t.Errorf("trim : %q %q", q, msg)
	}
	for nom, v := range map[string]any{"espaces": "   ", "1001": strings.Repeat("a", 1001), "nombre": 42, "nil": nil, "tableau": []any{"x"}} {
		if _, msg := validerQuestion(v); msg == "" {
			t.Errorf("%s devrait être refusé", nom)
		}
	}
	// 1 000 caractères accentués = 2 000 octets : on compte les caractères, pas les octets.
	if _, msg := validerQuestion(strings.Repeat("é", 1000)); msg != "" {
		t.Errorf("1000 caractères acceptés : %q", msg)
	}
	if _, msg := validerQuestion(strings.Repeat("é", 1001)); msg == "" {
		t.Error("1001 caractères accentués refusés")
	}
}

func TestRefusAvantLeModele(t *testing.T) {
	// Aucun client : si la validation laissait passer, le test planterait au lieu de passer.
	a := &App{Delai: time.Second}
	cas := map[string]struct {
		corps  string
		statut int
	}{
		"cas 11 : trois espaces":      {`{"question":"   "}`, 400},
		"cas 12 : 1001 car. nettoyés": {`{"question":" ` + strings.Repeat("a", 1001) + ` "}`, 400},
		"question non texte":          {`{"question":["x"]}`, 400},
		"question absente":            {`{}`, 400},
		"JSON invalide":               {`{pas du json`, 400},
		"prompt inconnu":              {`{"question":"ok","prompt":"Z"}`, 400},
		"prompt hérité":               {`{"question":"ok","prompt":"constructor"}`, 400},
		"prompt tableau":              {`{"question":"ok","prompt":["A"]}`, 400},
		"prompt nombre":               {`{"question":"ok","prompt":1}`, 400},
		"corps trop gros":             {`{"question":"` + strings.Repeat("a", 30000) + `"}`, 413},
	}
	for nom, c := range cas {
		resp, corps := poster(t, a, c.corps)
		if resp.StatusCode != c.statut || !strings.Contains(string(corps), `"erreur"`) {
			t.Errorf("%s : statut %d (attendu %d), corps %s", nom, resp.StatusCode, c.statut, corps)
		}
	}
}

func TestFluxRAGComplet(t *testing.T) {
	f := nouveauFaux(t, 0, "Selon [AUTH-01], 30 minutes. Voir aussi [ZZZ-99], COVID-19 et AUTH-02.")
	resp, corps := poster(t, appDeTest(f.client()), `{"question":"Combien de temps ?"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("statut %d : %s", resp.StatusCode, corps)
	}
	var s Sortie
	if err := json.Unmarshal(corps, &s); err != nil {
		t.Fatal(err)
	}

	if len(s.Passages) != passagesRenvoyes || s.Passages[0].ID != "AUTH-01" || s.Passages[1].ID != "AUTH-02" || s.Passages[2].ID != "PROFIL-01" {
		t.Errorf("passages renvoyés inattendus : %+v", s.Passages)
	}
	for i := 1; i < len(s.Passages); i++ {
		if *s.Passages[i].Score > *s.Passages[i-1].Score {
			t.Error("scores non triés du plus grand au plus petit")
		}
	}
	if strings.Contains(string(corps), `"vecteur"`) {
		t.Error("les vecteurs ne doivent pas être renvoyés")
	}
	// [AUTH-01] et [ZZZ-99] entre crochets, AUTH-02 connu sans crochets ; « COVID-19 » n'est pas une citation.
	if len(s.SourcesCitees) != 3 || len(s.SourcesInvalides) != 1 || s.SourcesInvalides[0] != "ZZZ-99" || slices.Contains(s.SourcesCitees, "COVID-19") {
		t.Errorf("sources : citées %v, invalides %v", s.SourcesCitees, s.SourcesInvalides)
	}
	if s.Tokens == nil || s.Tokens.TotalTokens != 15 || s.Prompt != "B" {
		t.Errorf("tokens %+v, prompt %q", s.Tokens, s.Prompt)
	}

	// Ce que le modèle a réellement reçu : modèle, prompt B, passages, question.
	modele, systeme, utilisateur := f.recu()
	if modele != modeleTest || systeme != prompts["B"] {
		t.Errorf("modèle %v, système %q", modele, systeme)
	}
	for _, attendu := range []string{"[AUTH-01] Durée du lien\n30 minutes", "[PROFIL-01]", "Question : Combien de temps ?"} {
		if !strings.Contains(utilisateur, attendu) {
			t.Errorf("le modèle n'a pas reçu %q", attendu)
		}
	}
	if strings.Contains(utilisateur, "EXPORT-01") {
		t.Error("un passage hors des passages renvoyés a été envoyé")
	}
}

func TestPromptAChoisi(t *testing.T) {
	f := nouveauFaux(t, 0, "ok")
	poster(t, appDeTest(f.client()), `{"question":"salut","prompt":"A"}`)
	if _, systeme, _ := f.recu(); systeme != prompts["A"] {
		t.Error("le prompt A n'a pas été utilisé")
	}
}

func TestRAGOffEnvoieLesPassagesFixes(t *testing.T) {
	f := nouveauFaux(t, 0, "ok")
	a := &App{Client: f.client(), Delai: time.Second, Fixes: []PassageRep{{ID: "AUTH-01", Titre: "t", Texte: "x"}, {ID: "AUTH-02", Titre: "t", Texte: "y"}}}
	resp, corps := poster(t, a, `{"question":"salut"}`)
	if resp.StatusCode != 200 || strings.Contains(string(corps), `"score"`) {
		t.Errorf("statut %d, corps %s", resp.StatusCode, corps)
	}
}

func TestErreursDuService(t *testing.T) {
	cas := map[string]struct {
		a      func() *App
		statut int
	}{
		"panne simulée": {func() *App { return &App{Delai: time.Second, Simulate: "erreur"} }, 502},
		"délai simulé":  {func() *App { return &App{Delai: 50 * time.Millisecond, Simulate: "delai"} }, 504},
		"index absent":  {func() *App { return &App{Delai: time.Second} }, 500},
		"clé refusée": {func() *App {
			c := nouveauFaux(t, 0, "").client()
			c.Key = "mauvaise"
			return appDeTest(c)
		}, 502},
		"réponse vide du modèle": {func() *App { return appDeTest(nouveauFaux(t, 0, "   ").client()) }, 502},
		"API trop lente": {func() *App {
			a := appDeTest(nouveauFaux(t, 500*time.Millisecond, "").client())
			a.Delai = 50 * time.Millisecond
			return a
		}, 504},
	}
	for nom, c := range cas {
		resp, corps := poster(t, c.a(), `{"question":"salut"}`)
		if resp.StatusCode != c.statut || !strings.Contains(string(corps), `"erreur"`) {
			t.Errorf("%s : statut %d (attendu %d), corps %s", nom, resp.StatusCode, c.statut, corps)
		}
	}
}

// Le contrat JSON lu par la page et par `essais` : si une clé change de nom, ce test le dit.
func TestContratJSON(t *testing.T) {
	f := nouveauFaux(t, 0, "Selon [AUTH-01].")
	_, corps := poster(t, appDeTest(f.client()), `{"question":"salut"}`)
	var m map[string]any
	if err := json.Unmarshal(corps, &m); err != nil {
		t.Fatal(err)
	}
	for _, cle := range []string{"reponse", "prompt", "passages", "sourcesCitees", "sourcesInvalides", "dureeMs", "tokens"} {
		if _, ok := m[cle]; !ok {
			t.Errorf("clé %q absente de %s", cle, corps)
		}
	}
}

func TestVerifierCitations(t *testing.T) {
	connus := []string{"AUTH-01", "AUTH-02", "PROFIL-01"}
	fournis := []PassageRep{{ID: "AUTH-01"}, {ID: "PROFIL-01"}}
	cas := []struct {
		nom, texte   string
		citees, faux []string
	}{
		{"id seul entre crochets", "Voir [AUTH-01].", []string{"AUTH-01"}, nil},
		{"groupe à plusieurs ids", "Voir [AUTH-01, ZZZ-99].", []string{"AUTH-01", "ZZZ-99"}, []string{"ZZZ-99"}},
		{"id connu sans crochets (non fourni)", "Voir AUTH-02.", []string{"AUTH-02"}, []string{"AUTH-02"}},
		{"id connu sans crochets (fourni)", "Voir PROFIL-01.", []string{"PROFIL-01"}, nil},
		{"inconnu sans crochets ignoré", "Le COVID-19 n'est pas une source.", nil, nil},
		{"inconnu entre crochets signalé", "Norme [ISO-27].", []string{"ISO-27"}, []string{"ISO-27"}},
		{"connu mais non fourni", "Voir [AUTH-02].", []string{"AUTH-02"}, []string{"AUTH-02"}},
	}
	for _, c := range cas {
		citees, faux := verifierCitations(c.texte, connus, fournis)
		if !slices.Equal(citees, c.citees) || !slices.Equal(faux, c.faux) {
			t.Errorf("%s : citées %v (attendu %v), invalides %v (attendu %v)", c.nom, citees, c.citees, faux, c.faux)
		}
	}
}

func TestEmbeddingsRespecteLOrdreDesTextes(t *testing.T) {
	f := nouveauFaux(t, 0, "")
	v, err := f.client().Embeddings(context.Background(), []string{"a", "bb", "ccc"})
	if err != nil || len(v) != 3 || v[0][0] != 1 || v[1][0] != 2 || v[2][0] != 3 {
		t.Errorf("vecteurs %v, erreur %v", v, err)
	}
}

func TestPageServie(t *testing.T) {
	srv := httptest.NewServer((&App{}).routes())
	defer srv.Close()
	r, err := http.Get(srv.URL + "/")
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("GET / : %v %v", r, err)
	}
	defer r.Body.Close()
	page, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(page), "Réponse générée par IA, vérifiez les sources") {
		t.Error("avertissement absent de la page")
	}
}

func TestCosinus(t *testing.T) {
	if s, err := cosinus([]float64{1, 0}, []float64{1, 0}); err != nil || s != 1 {
		t.Errorf("identiques : %v %v", s, err)
	}
	if s, err := cosinus([]float64{1, 0}, []float64{0, 1}); err != nil || s != 0 {
		t.Errorf("orthogonaux : %v %v", s, err)
	}
	if _, err := cosinus([]float64{1, 2}, []float64{1}); err == nil {
		t.Error("tailles différentes acceptées")
	}
	if _, err := cosinus([]float64{0, 0}, []float64{1, 1}); err == nil {
		t.Error("norme nulle acceptée")
	}
}

func TestResoudreModele(t *testing.T) {
	for _, c := range []struct{ choix, attendu string }{
		{"", "mistralai/mistral-nemo"},                         // vide : le défaut, le moins cher
		{"nemotron", "nvidia/nemotron-3-ultra-550b-a55b:free"}, // alias
		{"acme/mon-modele", "acme/mon-modele"},                 // identifiant complet : tel quel
	} {
		if got := resoudre(modelesChat, c.choix, chatParDefaut); got != c.attendu {
			t.Errorf("resoudre(%q) = %q, attendu %q", c.choix, got, c.attendu)
		}
	}
	if got := resoudre(modelesEmbeddings, "", embeddingsParDefaut); got != "openai/text-embedding-3-small" {
		t.Errorf("embedding par défaut = %q", got)
	}
	for alias, id := range modelesEmbeddings {
		if id == "" || alias == "" {
			t.Errorf("entrée vide dans modelesEmbeddings : %q → %q", alias, id)
		}
	}
}

// Un index créé avec un autre modèle d'embeddings est refusé : les vecteurs ne seraient pas comparables.
func TestIndexAutreModeleRefuse(t *testing.T) {
	origine, _ := os.Getwd()
	os.Chdir(t.TempDir())
	t.Cleanup(func() { os.Chdir(origine) })
	os.WriteFile(cheminIndex, []byte(`{"modele":"ancien","passages":[{"id":"A-01","vecteur":[1]}]}`), 0o644)
	if _, err := chargerIndex("nouveau"); err == nil || !strings.Contains(err.Error(), "indexer") {
		t.Errorf("index d'un autre modèle accepté ou message peu clair : %v", err)
	}
	if idx, err := chargerIndex("ancien"); err != nil || idx == nil {
		t.Errorf("index du bon modèle refusé : %v", err)
	}
}

func TestMemeEmbeddingPourAEtBTemperatureFixeEtModeleReel(t *testing.T) {
	f := nouveauFaux(t, 0, "Réponse [AUTH-01]")
	a := appDeTest(f.client())
	var sorties [2]Sortie
	for i, prompt := range []string{"A", "B"} {
		_, corps := poster(t, a, `{"question":"Combien de temps ?","prompt":"`+prompt+`"}`)
		if err := json.Unmarshal(corps, &sorties[i]); err != nil {
			t.Fatal(err)
		}
	}
	embeddings, temperature := f.appels()
	if embeddings != 1 {
		t.Errorf("%d appels d'embeddings pour A et B, attendu 1", embeddings)
	}
	if sorties[0].Passages[0].ID != sorties[1].Passages[0].ID || *sorties[0].Passages[0].Score != *sorties[1].Passages[0].Score {
		t.Error("A et B n'ont pas reçu les mêmes passages")
	}
	if temp, ok := temperature.(float64); !ok || temp != 0 {
		t.Errorf("température = %v, attendu 0", temperature)
	}
	if sorties[0].Modele != "modele-reel" {
		t.Errorf("modèle rapporté = %q", sorties[0].Modele)
	}
}

func TestTop3(t *testing.T) {
	p := func(ids ...string) []PassageRep {
		var l []PassageRep
		for _, id := range ids {
			score := 0.5
			l = append(l, PassageRep{ID: id, Score: &score})
		}
		return l
	}
	rs := []resultat{
		{Cas: 1, Sortie: Sortie{Passages: p("AUTH-01")}, Statut: 200},
		{Cas: 1, Sortie: Sortie{Passages: p("EXPORT-01")}, Statut: 200},  // même cas pour B : seul le premier compte
		{Cas: 10, Sortie: Sortie{Passages: p("EXPORT-01")}, Statut: 200}, // SUPPORT-01 manque
		{Cas: 7, Sortie: Sortie{Passages: p("AUTH-01")}, Statut: 200},    // aucune source attendue : ignoré
	}
	if got := scoreTop3(rs); got != "1/2 (cas ratés : [10])" {
		t.Errorf("scoreTop3 = %q", got)
	}
}

func TestFluxSSE(t *testing.T) {
	const reponse = "Selon [AUTH-01], 30 minutes."
	f := nouveauFaux(t, 0, reponse)
	resp, corps := poster(t, appDeTest(f.client()), `{"question":"Combien de temps ?","flux":true}`)
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type %q : %s", ct, corps)
	}
	var noms []string
	var texte strings.Builder
	var fin Sortie
	var passages []PassageRep
	for _, bloc := range strings.Split(strings.TrimSpace(string(corps)), "\n\n") {
		nom, donnees, _ := strings.Cut(bloc, "\ndata: ")
		nom = strings.TrimPrefix(nom, "event: ")
		noms = append(noms, nom)
		switch nom {
		case "passages":
			json.Unmarshal([]byte(donnees), &passages)
		case "texte":
			var morceau string
			json.Unmarshal([]byte(donnees), &morceau)
			texte.WriteString(morceau)
		case "fin":
			json.Unmarshal([]byte(donnees), &fin)
		}
	}
	if !slices.Equal(noms, []string{"passages", "texte", "texte", "fin"}) {
		t.Errorf("événements : %v", noms)
	}
	if len(passages) != passagesRenvoyes || texte.String() != reponse || fin.Reponse != reponse {
		t.Errorf("passages %d, texte %q, fin %q", len(passages), texte.String(), fin.Reponse)
	}
	if fin.Tokens == nil || fin.Tokens.TotalTokens != 15 || !slices.Equal(fin.SourcesCitees, []string{"AUTH-01"}) || fin.PremierMs == 0 {
		t.Errorf("fin : tokens %+v, sources %v, premier mot %d ms", fin.Tokens, fin.SourcesCitees, fin.PremierMs)
	}

	// Une erreur avant le premier événement garde son vrai code HTTP (pas un 200 de flux).
	resp, _ = poster(t, &App{Client: f.client(), Delai: time.Second}, `{"question":"x","flux":true}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("index absent en flux : statut %d, attendu 500", resp.StatusCode)
	}
}
