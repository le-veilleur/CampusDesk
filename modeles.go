package main

import "cmp"

// Catalogue des modèles : alias → identifiant OpenRouter (liste de https://openrouter.ai/models, à tenir à jour).
// OPENROUTER_MODEL et EMBEDDING_MODEL acceptent un alias ci-dessous ou un identifiant complet.
// Changer de modèle = changer une ligne de .env, sans toucher au code.
var modelesChat = map[string]string{
	"nemo":        "mistralai/mistral-nemo", // le moins cher testé (~0,03 $ le million de tokens), bon en français
	"gemma":       "google/gemma-4-31b-it:free",
	"gemma-petit": "google/gemma-4-26b-a4b-it:free",
	"nemotron":    "nvidia/nemotron-3-ultra-550b-a55b:free",
	"glm":         "z-ai/glm-5.3:free",
	"auto":        "openrouter/free", // OpenRouter choisit lui-même un modèle gratuit : le modèle peut varier d'un appel à l'autre
	"payant":      "openai/gpt-4o-mini",
}

var modelesEmbeddings = map[string]string{
	"gratuit":    "nvidia/nemotron-3.5-embed-1b:free",
	"gratuit-8b": "nvidia/nemotron-3.5-embed-8b:free",
	"openai":     "openai/text-embedding-3-small", // celui du sujet, payant (quelques centimes)
}

const (
	chatParDefaut       = "nemo"   // les moins chers par défaut ; .env les remplace sans toucher au code
	embeddingsParDefaut = "openai" // text-embedding-3-small : ~0,02 $ le million de tokens
)

// resoudre rend l'identifiant OpenRouter pour un alias, ou le choix tel quel s'il n'est pas un alias.
func resoudre(catalogue map[string]string, choix, defaut string) string {
	choix = cmp.Or(choix, defaut)
	if id, ok := catalogue[choix]; ok {
		return id
	}
	return choix
}
