# Deploy e release — artex-global

**Perfil:** Serviço de análise defensiva e CLI. **Próxima promoção: pendente.** Este documento é o ponto de entrada para execução: se já houver runbook abaixo, use a revisão correspondente ao candidato. Não copie configs de produção, não inclua valores de segredos e não trate este checklist como autorização para publicar.

**Runbooks e contratos de origem:** `CHANGELOG.md`, workflow de release e docs de operação; não confundir deploy do backend com entrega dos adaptadores.

## 1. Preparação
1. Abra o Change de promoção/release com dono, alvo, SHA completo, digest, impacto e link do runbook. Separe build, staging/homologação, produção/canal estável e verificação.
2. Fixar imagem, binário e revisão de configuração. Delimitar ambiente isolado e dados sintéticos; release exige review de origem e orçamento.
3. Registre a revisão ativa e a última revisão anterior recuperável. Confirme acesso, capacidade, origem do bundle, compatibilidade com clientes/dados, backups e condição de parada. Se não houver comando confiável de deploy para o ambiente, o gate está **pendente**; não improvise um comando nem publique a partir de um arquivo explicativo.

## 2. Homologação e critérios de aceite
1. Health e smoke benigno com recibo; confirmar persistência, aprovações e compatibilidade com adaptadores, sem executar testes ofensivos.
2. Prove o resultado esperado com o artefato de fato instalado/servido, na mesma revisão e ambiente. Guarde um caso negativo que detectaria deploy incompleto ou incompatibilidade. Não use CI local ou ambiente simulado como se fosse produção.
3. Só promova depois de autorização aplicável. Registre o comando/workflow efetivo, SHA, ambiente e saúde pós-promoção. Para pacotes e CLIs, a promoção é mover o artefato verificado para o canal estável; não invente um serviço web.

## 3. Reversão, recuperação e parada
- Manter versão e backup anteriores e ensaiar reversão em ambiente isolado; não inferir rollback a partir de imagens disponíveis.
- Pare se revisão, digest, ambiente, backup, auth ou teste divergirem do candidato. Capture o erro e próximo responsável; não execute novamente às cegas. Se o estado novo não pode ser lido pela versão anterior, pare até existir plano verificável de restore ou roll-forward.
- Atualize [PRODUCTION.md](PRODUCTION.md) com o que ocorreu, inclusive canário parcial, rollback e prova que faltou. Atualize no [roadmap](ROADMAP.md) somente o que o recibo comprovar.
