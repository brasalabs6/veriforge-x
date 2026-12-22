# Production — artex-global

> **Função deste arquivo:** descrever somente o estado publicado/implantado comprovável. Data-base: 18/12/2026 (Brasília). Um plano ou PR não altera esta página para «verificado».

## Estado observado
- **Tipo de entrega:** Serviço de análise defensiva e CLI.
- **Evidência:** SRV02 global.8 ativo; o build-info do binário liga a revisão a [#4](https://github.com/brasalabs6/artex-global/pull/4). Não implica smoke atual nem CI verde.
- **Referências canônicas:** `CHANGELOG.md`, workflow de release e docs de operação; não confundir deploy do backend com entrega dos adaptadores.
- **Responsável pelo status:** mantenedor do repositório ou responsável registrado no runbook. A identidade do operador da próxima promoção ainda precisa constar no respectivo recibo.
- **Promoção por este commit:** nenhuma. Gaps e critérios de release continuam **pendentes** no [roadmap](ROADMAP.md).

## Recibo exigido a cada release, deploy, canário ou rollback
Registre por componente: ambiente ou canal; versão e SHA imutável; digest do artefato quando houver; data/hora UTC; destino e cobertura do rollout; responsável; link de execução e smoke posterior na mesma revisão e ambiente; versão anterior e resultado de restauração/rollback. Não registre tokens, listas privativas ou segredos. Se uma coluna não se aplica ao perfil, escreva «não aplicável» e por quê. Se a prova está faltando, escreva «não confirmado», e não «pronto».

**Regra de escrita:** «em revisão», «integrado», «publicado», «implantado» e «validado no alvo» são conclusões separadas. Um CI verde, release publicada ou health sem identidade da versão não substitui o recibo da jornada.
