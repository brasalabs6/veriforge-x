# Roadmap de prontidão — veriforge-x

**Perfil:** Serviço de análise defensiva e CLI. Este índice não substitui o catálogo dos Goals e Changes nem o estado de execução. Preserve seus IDs, histórico e responsáveis.

**Fontes existentes:** `CHANGELOG.md`, workflow de release e docs de operação.  
**Estado operacional:** [PRODUCTION.md](PRODUCTION.md) · **Como validar/publicar:** [DEPLOY.md](DEPLOY.md)

## Implementado ou comprovado
- Código-fonte independente VeryForge (`veriforge-x`) com backend Go, frontend Next.js embutido, motor de grafos, pipeline multiagente, proxy de gravação, pacote de defesa/detecção e gates de CI.
- Nenhum deploy, release ou promoção foi executado a partir deste repositório.

## Pendências
- [ ] **Alinhamento do candidato:** comprovar build, testes, smoke defensivo e planejar rollback com evidência.
- [ ] **Responsável e escopo:** indicar IDs dos Goals/Changes, dono nominal, pré-condições, revisão e destino de homologação.
- [ ] **Teste discriminante:** Health e smoke benigno com recibo; confirmar persistência, aprovações e compatibilidade com adaptadores, sem executar testes ofensivos.
- [ ] **Recuperação:** Manter versão e backup anteriores e ensaiar reversão em ambiente isolado; não inferir rollback a partir de imagens disponíveis.
- [ ] **Promoção e comprovante:** autorização, artefato imutável, versão corrente e smoke datado no mesmo alvo. Anexar evidências antes de fechar.
