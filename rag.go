package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"regexp"
	"slices"
)

// shortcut: chemins relatifs au dossier courant, lancer les commandes depuis la racine du projet.
const (
	cheminCorpus = "corpus.json"
	cheminIndex  = "index.json"
)

type Passage struct {
	ID      string    `json:"id"`
	Titre   string    `json:"titre"`
	Version int       `json:"version"`
	Texte   string    `json:"texte"`
	Vecteur []float64 `json:"vecteur,omitempty"`
}

type Index struct {
	Modele   string    `json:"modele"`
	Passages []Passage `json:"passages"`
}

// PassageRep est un passage tel qu'il est renvoyé à l'interface : sans vecteur, avec son score.
type PassageRep struct {
	ID    string   `json:"id"`
	Titre string   `json:"titre"`
	Texte string   `json:"texte"`
	Score *float64 `json:"score,omitempty"`
}

func (p Passage) rep() PassageRep { return PassageRep{ID: p.ID, Titre: p.Titre, Texte: p.Texte} }

func chargerCorpus() ([]Passage, error) {
	donnees, err := os.ReadFile(cheminCorpus)
	if err != nil {
		return nil, err
	}
	var corpus []Passage
	if err := json.Unmarshal(donnees, &corpus); err != nil {
		return nil, err
	}
	return corpus, nil
}

// chargerIndex rend nil sans erreur si index.json n'existe pas encore.
// Chargé une fois au démarrage : après un réindexage, relancer le serveur.
func chargerIndex(modele string) (*Index, error) {
	donnees, err := os.ReadFile(cheminIndex)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var idx Index
	if err := json.Unmarshal(donnees, &idx); err != nil {
		return nil, err
	}
	if idx.Modele != modele {
		return nil, fmt.Errorf("index.json a été créé avec %q, le modèle d'embeddings actuel est %q : relancez go run . indexer", idx.Modele, modele)
	}
	// Un index vide, abîmé ou édité à la main échouerait sinon à chaque question, très loin de la cause.
	if len(idx.Passages) == 0 {
		return nil, errors.New("index.json ne contient aucun passage, relancez go run . indexer")
	}
	for _, p := range idx.Passages {
		if len(p.Vecteur) == 0 || len(p.Vecteur) != len(idx.Passages[0].Vecteur) {
			return nil, fmt.Errorf("index.json : vecteur absent ou de taille différente pour %s, relancez go run . indexer", p.ID)
		}
	}
	return &idx, nil
}

func texteAIndexer(p Passage) string { return p.Titre + "\n" + p.Texte }

// score = somme(a[i]*b[i]) / (racine(somme(a[i]²)) * racine(somme(b[i]²)))
func cosinus(a, b []float64) (float64, error) {
	if len(a) != len(b) {
		return 0, errors.New("vecteurs de tailles différentes")
	}
	var produit, normeA, normeB float64
	for i := range a {
		produit += a[i] * b[i]
		normeA += a[i] * a[i]
		normeB += b[i] * b[i]
	}
	if normeA == 0 || normeB == 0 {
		return 0, errors.New("vecteur de norme nulle")
	}
	return produit / (math.Sqrt(normeA) * math.Sqrt(normeB)), nil
}

// passagesRenvoyes : le sujet demande les trois premiers passages. Ce n'est pas réglé sur les cas de test :
// le cas 10 (vérification finale) échoue parce que SUPPORT-01 est au rang 4 pour une question qui mêle deux sujets.
const passagesRenvoyes = 3

// rechercher rend les passagesRenvoyes passages les plus proches de la question, du plus au moins proche.
func rechercher(ctx context.Context, c *Client, idx *Index, question string) ([]PassageRep, error) {
	vecteur, err := c.VecteurQuestion(ctx, question)
	if err != nil {
		return nil, err
	}
	trouves := make([]PassageRep, 0, len(idx.Passages))
	for _, p := range idx.Passages {
		score, err := cosinus(vecteur, p.Vecteur)
		if err != nil {
			return nil, fmt.Errorf("%s : %w", p.ID, err)
		}
		rep := p.rep()
		rep.Score = &score
		trouves = append(trouves, rep)
	}
	slices.SortStableFunc(trouves, func(a, b PassageRep) int { return cmp.Compare(*b.Score, *a.Score) })
	return trouves[:min(passagesRenvoyes, len(trouves))], nil
}

var (
	reID      = regexp.MustCompile(`\b[A-Z]+-\d{2}\b`)
	reCrochet = regexp.MustCompile(`\[[^\]]*\]`)
)

// verifierCitations rend les sources citées par la réponse (dans l'ordre d'apparition) et, parmi elles,
// celles qui n'ont pas été fournies au modèle.
// Une citation = un identifiant entre crochets (« [AUTH-01] », « [AUTH-01, ZZZ-99] »), ou un identifiant
// du corpus écrit sans crochets. Un motif hors crochets comme « COVID-19 » n'en est pas une ;
// entre crochets, un identifiant inconnu est volontairement signalé : le prompt demande ce format.
func verifierCitations(texte string, connus []string, fournis []PassageRep) (citees, invalides []string) {
	citees, invalides = []string{}, []string{}
	groupes := reCrochet.FindAllStringIndex(texte, -1)
	for _, m := range reID.FindAllStringIndex(texte, -1) {
		id := texte[m[0]:m[1]]
		entreCrochets := slices.ContainsFunc(groupes, func(g []int) bool { return m[0] >= g[0] && m[1] <= g[1] })
		if (entreCrochets || slices.Contains(connus, id)) && !slices.Contains(citees, id) {
			citees = append(citees, id)
		}
	}
	for _, id := range citees {
		if !slices.ContainsFunc(fournis, func(p PassageRep) bool { return p.ID == id }) {
			invalides = append(invalides, id)
		}
	}
	return citees, invalides
}
