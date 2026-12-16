package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// OpenRouter parle le même protocole qu'OpenAI : deux routes suffisent, pas de SDK.
type Client struct {
	BaseURL   string
	Key       string
	Modele    string // modèle de génération
	ModeleEmb string // modèle d'embeddings (un index créé avec un autre modèle est refusé)
	HTTP      *http.Client
	questions struct { // embeddings des questions déjà posées : A et B reçoivent les mêmes passages pour un seul appel
		sync.Mutex
		vecteurs map[string][]float64
	}
}

// pret : la clé est renseignée (les modèles ont une valeur par défaut).
func (c *Client) pret() bool { return c.Key != "" }

// Usage reprend les noms de champs d'OpenRouter (snake_case), la page les lit tels quels.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// envoyerJSON poste un corps JSON et rend la réponse ouverte (à fermer par l'appelant) ; un statut hors 2xx est une erreur.
func (c *Client) envoyerJSON(ctx context.Context, chemin string, corps any) (*http.Response, error) {
	donnees, err := json.Marshal(corps)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+chemin, bytes.NewReader(donnees))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Key)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		extrait, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		return nil, fmt.Errorf("OpenRouter %s : %s", resp.Status, extrait)
	}
	return resp, nil
}

func (c *Client) post(ctx context.Context, chemin string, corps, sortie any) error {
	resp, err := c.envoyerJSON(ctx, chemin, corps)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(sortie)
}

// Prechauffer ouvre la connexion TLS vers OpenRouter avant la première question : le premier mot arrive plus vite.
func (c *Client) Prechauffer() {
	debut := time.Now()
	ctx, annuler := context.WithTimeout(context.Background(), 10*time.Second)
	defer annuler()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.BaseURL, nil)
	if err != nil {
		return
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		log.Printf("préchauffage d'OpenRouter impossible : %v", err)
		return
	}
	resp.Body.Close()
	log.Printf("connexion à OpenRouter préchauffée (%d ms)", time.Since(debut).Milliseconds())
}

// Embeddings envoie tout le lot en un appel et rend les vecteurs dans l'ordre des textes.
func (c *Client) Embeddings(ctx context.Context, textes []string) ([][]float64, error) {
	var r struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := c.post(ctx, "/embeddings", map[string]any{"model": c.ModeleEmb, "input": textes}, &r); err != nil {
		return nil, err
	}
	vecteurs := make([][]float64, len(textes))
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= len(textes) {
			return nil, fmt.Errorf("embeddings : rang %d inattendu", d.Index)
		}
		vecteurs[d.Index] = d.Embedding
	}
	for i, v := range vecteurs {
		if v == nil {
			return nil, fmt.Errorf("embeddings : vecteur manquant pour le texte %d", i)
		}
	}
	return vecteurs, nil
}

// VecteurQuestion rend l'embedding d'une question, calculé une seule fois.
// Le cache est vidé d'un coup à 256 questions : la mémoire reste bornée.
func (c *Client) VecteurQuestion(ctx context.Context, question string) ([]float64, error) {
	c.questions.Lock()
	v, connu := c.questions.vecteurs[question]
	c.questions.Unlock()
	if connu {
		log.Print("embedding de la question : déjà calculé (cache)")
		return v, nil
	}
	debut := time.Now()
	vecteurs, err := c.Embeddings(ctx, []string{question})
	if err != nil {
		return nil, err
	}
	log.Printf("embedding de la question calculé (%s, %d ms)", c.ModeleEmb, time.Since(debut).Milliseconds())
	c.questions.Lock()
	defer c.questions.Unlock()
	if c.questions.vecteurs == nil || len(c.questions.vecteurs) >= 256 {
		c.questions.vecteurs = map[string][]float64{}
	}
	c.questions.vecteurs[question] = vecteurs[0]
	return vecteurs[0], nil
}

// morceauChat : la réponse complète (message) et un morceau de flux (delta) ont la même forme chez OpenRouter.
type morceauChat struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"` // erreur survenue en plein flux : le statut HTTP est déjà 200
}

// lireFlux lit la réponse en flux (SSE), appelle texte pour chaque morceau et rend la réponse complète.
func lireFlux(corps io.Reader, texte func(string)) (Sortie, error) {
	var s Sortie
	var contenu strings.Builder
	sc := bufio.NewScanner(corps)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		donnees, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok || donnees == "[DONE]" { // les commentaires « : OPENROUTER PROCESSING » sont ignorés
			continue
		}
		var m morceauChat
		if json.Unmarshal([]byte(donnees), &m) != nil {
			continue
		}
		if m.Error != nil {
			return s, fmt.Errorf("OpenRouter, en cours de flux : %s", m.Error.Message)
		}
		s.Modele = cmp.Or(m.Model, s.Modele)
		if m.Usage != nil { // arrive dans le dernier morceau (stream_options.include_usage)
			s.Tokens = m.Usage
		}
		if len(m.Choices) > 0 && m.Choices[0].Delta.Content != "" {
			contenu.WriteString(m.Choices[0].Delta.Content)
			texte(m.Choices[0].Delta.Content)
		}
	}
	s.Reponse = contenu.String()
	return s, sc.Err()
}

// Chat rend le texte généré (Reponse), l'usage de tokens (Tokens, nil si le fournisseur ne le renvoie pas)
// et le modèle qui a réellement répondu (Modele, celui annoncé par OpenRouter, vide s'il n'en dit rien).
// Si texte n'est pas nil, la réponse est demandée en flux et texte reçoit chaque morceau dès son arrivée.
// Température fixée à 0 : les essais A/B comparent des prompts, pas du hasard.
func (c *Client) Chat(ctx context.Context, systeme, utilisateur string, texte func(string)) (Sortie, error) {
	messages := []map[string]string{{"role": "user", "content": utilisateur}}
	if systeme != "" {
		messages = slices.Insert(messages, 0, map[string]string{"role": "system", "content": systeme})
	}
	requete := map[string]any{"model": c.Modele, "messages": messages, "temperature": 0}
	var s Sortie
	var err error
	if texte == nil {
		var r morceauChat
		if err = c.post(ctx, "/chat/completions", requete, &r); err == nil && len(r.Choices) > 0 {
			s = Sortie{Reponse: r.Choices[0].Message.Content, Tokens: r.Usage, Modele: r.Model}
		}
	} else {
		requete["stream"], requete["stream_options"] = true, map[string]bool{"include_usage": true}
		var resp *http.Response
		if resp, err = c.envoyerJSON(ctx, "/chat/completions", requete); err == nil {
			defer resp.Body.Close()
			s, err = lireFlux(resp.Body, texte)
		}
	}
	if err != nil {
		return Sortie{}, err
	}
	if strings.TrimSpace(s.Reponse) == "" {
		// Un modèle de raisonnement peut épuiser son budget sans écrire : mieux vaut une erreur qu'une carte vide.
		return Sortie{}, fmt.Errorf("chat : réponse vide")
	}
	return s, nil
}
