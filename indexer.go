package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// runIndexer calcule un embedding par passage (un seul appel) et écrit index.json.
func runIndexer(c *Client) error {
	corpus, err := chargerCorpus()
	if err != nil {
		return err
	}
	if len(corpus) == 0 {
		return fmt.Errorf("%s ne contient aucun passage", cheminCorpus)
	}
	textes := make([]string, len(corpus))
	for i, p := range corpus {
		textes[i] = texteAIndexer(p)
	}
	fmt.Printf("indexation de %d passages avec %s…\n", len(corpus), c.ModeleEmb)
	ctx, annuler := context.WithTimeout(context.Background(), 60*time.Second)
	defer annuler()
	vecteurs, err := c.Embeddings(ctx, textes)
	if err != nil {
		return err
	}
	for i := range corpus {
		corpus[i].Vecteur = vecteurs[i]
	}
	donnees, err := json.Marshal(Index{Modele: c.ModeleEmb, Passages: corpus})
	if err != nil {
		return err
	}
	if err := os.WriteFile(cheminIndex, donnees, 0o644); err != nil {
		return err
	}
	fmt.Printf("%d passages indexés (%s)\n", len(corpus), c.ModeleEmb)
	return nil
}
