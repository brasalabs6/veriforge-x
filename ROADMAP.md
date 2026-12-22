# Roadmap de prontidão — artex-global

**Perfil:** Serviço de análise defensiva e CLI. Este índice não substitui o catálogo dos Goals e Changes nem o estado de execução. Preserve seus IDs, histórico e responsáveis. Se existir roadmap detalhado abaixo, mantenha nele o checklist completo da engenharia; esta página registra os marcos de adoção e usa links para evitar duas fontes de verdade.

**Fontes existentes:** `CHANGELOG.md`, workflow de release e docs de operação; não confundir deploy do backend com entrega dos adaptadores.  
**Estado operacional:** [PRODUCTION.md](PRODUCTION.md) · **Como validar/publicar:** [DEPLOY.md](DEPLOY.md)

## Implementado ou comprovado
- SRV02 global.8 ativo; o build-info do binário liga a revisão a [#4](https://github.com/brasalabs6/artex-global/pull/4). Não implica smoke atual nem CI verde.
- O que aparece apenas em PR, piloto, execução local ou ambiente não atestado continua com esse rótulo; não promovido.

## Pendências
- [ ] **Alinhamento do candidato:** Recuperar diagnóstico do CI, comprovar smoke defensivo e planejar rollback com evidência.
- [ ] **Responsável e escopo:** indicar IDs dos Goals/Changes, dono nominal, pré-condições, revisão e destino de homologação.
- [ ] **Teste discriminante:** Health e smoke benigno com recibo; confirmar persistência, aprovações e compatibilidade com adaptadores, sem executar testes ofensivos.
- [ ] **Recuperação:** Manter versão e backup anteriores e ensaiar reversão em ambiente isolado; não inferir rollback a partir de imagens disponíveis.
- [ ] **Promoção e comprovante:** autorização, artefato imutável, versão corrente e smoke datado no mesmo alvo. Anexar evidências antes de fechar.

Para cada item que mudar, preserve: ID, estado, dono, dependência, revisão ambiente/canal, resultado esperado, prova e próxima ação. Um PR fechado sem merge continua cancelado ou substituído, não integrado.
