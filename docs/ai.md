# AI and Semantic Search

VaultDB integrates AI-powered semantic search via pluggable embedding providers.

## Overview

The AI subsystem provides:
- Text-to-vector embedding generation
- Semantic similarity search
- One HTTP embedding adapter with two supported response shapes
- LRU caching for performance

## Configuration

```yaml
ai:
  provider: "openai"        # "openai" or "ollama"
  endpoint: "https://api.openai.com/v1/embeddings"  # API URL
  model: "text-embedding-3-small"         # Model name
  api_key: "sk-..."         # Or use VAULTDB_AI_API_KEY env var
  cache_enabled: false        # Enable LRU cache
  cache_size: 1000           # Max cached entries
```

## Supported Providers

### OpenAI-Compatible

Works with OpenAI API and any OpenAI-compatible endpoint:

```yaml
ai:
  provider: "openai"
  endpoint: "https://api.openai.com/v1/embeddings"
  model: "text-embedding-3-small"
  api_key: "sk-..."
```

### Ollama

Works with local Ollama instance:

```yaml
ai:
  provider: "ollama"
  endpoint: "http://localhost:11434/api/embeddings"
  model: "nomic-embed-text"
```

## SQL Functions

### AI_EMBED(text)

Generate an embedding vector for the given text.

```sql
SELECT AI_EMBED('VaultDB is a SQL database');
-- Returns: [0.012, -0.034, 0.056, ...]
```

### The SEMANTIC_MATCH operator

Match operands above the cosine similarity threshold. This Boolean operator does not add a ranking column.

```sql
SELECT * FROM articles
WHERE content SEMANTIC_MATCH 'database indexing techniques';
```

## Creating a Table with Embeddings

```sql
CREATE TABLE articles (
    id INT AUTO_INCREMENT PRIMARY KEY,
    title TEXT,
    content TEXT,
    embedding VECTOR
);

-- Insert with manual embedding
INSERT INTO articles (title, content, embedding)
VALUES ('B-tree Indexes', 'B-tree indexes are...', '[0.1, 0.2]');

-- Insert with AI-generated embedding
INSERT INTO articles (title, content, embedding)
VALUES ('Hash Indexes', 'Hash indexes provide...', AI_EMBED('Hash indexes provide fast equality lookups'));
```

## Semantic Search Example

```sql
-- Find articles about indexing
SELECT id, title
FROM articles
WHERE content SEMANTIC_MATCH 'how to speed up queries'
ORDER BY id
LIMIT 5;
```

## Embedding Cache

Enabling `cache_enabled` wraps the HTTP adapter in an optional LRU cache. The concurrent-hit regression passed three race runs after LRU operations were moved under an exclusive lock. Coverage of the full provider path and ownership of returned vectors are still open. See the [cache regression and measurements](remediation/measurements/dot-ast-cache/RESULTS.md).

The cache uses a configurable entry limit. The standalone server uses no TTL for this cache.

## Retry Logic

The HTTP embedder retries failed requests:

| Attempt | Delay | Condition |
|---------|-------|-----------|
| 1 | None | First request |
| 2 | 500 ms | HTTP 429, 5xx or timeout from attempt 1 |
| 3 | 1 s | HTTP 429, 5xx or timeout from attempt 2 |

Non-retryable errors (401, 400) fail immediately.

## NoopEmbedder

Without an embedding provider, `AI_EMBED` and text operands of `SEMANTIC_MATCH` return a configuration error. The operator can compare two existing vectors without calling the provider.

## Programmatic Usage

This package is internal to the VaultDB module. These calls are available to code in that module.

```go
import "vaultdb/internal/core/ai"

// Create embedder
embedder := ai.NewHTTPEmbedder("https://api.openai.com/v1/embeddings", "text-embedding-3-small", "sk-...")

// Generate embedding
vec, err := embedder.Embed(ctx, "Hello, world!")
```
