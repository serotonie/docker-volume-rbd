# Audit du driver Docker RBD

Date : 1 décembre 2026. Périmètre : sources amont `670f07feba12564ee175d7ad0190c67f5fc32ec6`, plugin installé `wetopi/rbd:latest` version déclarée 4.1.0, Docker Engine 29.10.1 et client Ceph local 21.2.0. Le cluster de production est sous Tentacle d'après son administrateur ; son numéro de correctif n'est pas vérifié. Le passage à Umbrella attend une mise à niveau des CPU. Les sources ne sont pas prouvées identiques au binaire installé. L'état du cluster, les fonctionnalités des images et les droits Ceph n'ont pas pu être vérifiés : l'identité utilisée pour les commandes locales ne dispose pas de keyring. Aucun test destructif ni déploiement n'a été effectué. L'administrateur demande de ne pas toucher au cluster pendant la maintenance d'un hôte.

Les constats ci-dessous décrivent la révision amont auditée. Le fork local impose désormais le mapping krbd exclusif, suit les IDs de montage, refuse les états inconnus, conserve les images après initialisation incertaine et remonte les erreurs de nettoyage. Il persiste aussi les références dans `.docker-volume-rbd/mount-state.json` sous la racine propagée, avec écriture atomique et permissions restreintes, puis les réconcilie au démarrage avec les montages et mappings visibles. Un journal absent ou incohérent face à un montage actif provoque un échec fermé. Cette réconciliation est couverte par des tests unitaires, mais doit encore être validée par des essais d'intégration plugin/daemon sur un cluster de test. La sécurité réelle du fencing et la reprise après crash restent à valider en production-like.

Validation de la mise à jour locale : `go test -race -count=1 -tags=tentacle ./...` réussit dans l'image de développement Docker et l'image runtime est construite sur amd64 ; les bibliothèques de build et du runtime sont en version Tentacle 20.2.5. Les tests simulent notamment les références multiples, les journaux absents ou invalides, les montages restaurés et incomplets, les erreurs de nettoyage et les timeouts. Aucun test d'intégration Ceph, de compatibilité des autres architectures ou de bascule n'a été exécuté pour cette mise à jour.

## Constat et priorités

### Critique — absence de garantie d'un seul montage en écriture

`lib/rbd-driver-private.go:12` mappe sans `--exclusive`. `lib/rbd-driver-public.go:204` se contente d'un avertissement en cas de watchers ou d'erreur de lecture de leur état. Les watchers ne sont ni un verrou ni une preuve fiable de la mort d'un hôte. Le verrou `exclusive-lock` Ceph, à lui seul, permet par défaut des transferts coopératifs entre clients : deux systèmes de fichiers non distribués peuvent donc être montés simultanément. MMP ext4 est une protection complémentaire, pas une garantie générale de fencing ; les images existantes peuvent ne pas avoir MMP et d'autres systèmes de fichiers sont possibles.

Recommandation : concevoir et tester un mode monopossesseur avec `rbd device map --exclusive`, vérifier explicitement les fonctionnalités de chaque image et les droits de blocklist Ceph (`profile rbd`), et refuser le montage si les préconditions ne sont pas satisfaites. Ne pas activer ce changement en production sans inventaire des images et essai de reprise. Valider notamment si les délais de récupération et les erreurs remontées sont acceptables pour Swarm, si krbd et la version du noyau supportent les options requises, et ce qui arrive lors du retour d'un hôte blocklisté. Ne jamais casser un verrou ou supprimer une blocklist manuellement sur la seule foi de l'état Swarm.

Le fencing au niveau stockage doit empêcher les écritures de l'ancien client avant l'accès du nouveau ; il ne remplace pas nécessairement un fencing de l'hôte pour les autres ressources ou effets externes de l'application. Prévoir une procédure de récupération pour ext4/MMP après crash et tester le retour de l'ancien hôte. Les partitions réseau et les échecs de quorum doivent rester en échec fermé, sans promesse de bascule rapide.

### Critique — nettoyage non fiable et commandes continuant après timeout

`lib/sh.go:33` abandonne l'attente après expiration sans arrêter la commande : un `map`, `mount` ou `mkfs` peut encore agir après que l'appelant croit l'opération échouée. `lib/rbd-driver-public.go:156` tente un nettoyage/suppression après échec de création et ignore les erreurs de nettoyage. `FreeUpRbdImage` ignore les erreurs de démontage et d'unmap et renvoie toujours le succès ; `lib/rbd-driver-private.go:21` masque aussi la plupart des erreurs d'unmap. Un nettoyage doit être limité aux ressources effectivement acquises, renvoyer les erreurs et vérifier l'état réel après timeout ; une suppression automatique ne doit jamais courir en concurrence avec une commande encore active.

### Élevé — cycle de vie Docker incomplet

Dans la révision amont, `lib/rbd-docker.go:189` et `:211` ignorent les identifiants `MountRequest.ID` et `UnmountRequest.ID`. Le fork local suit ces références et persiste leur état, afin de restaurer les montages au redémarrage du plugin sans démonter une ressource appartenant à un autre appel. Il reste à valider l'idempotence et la réconciliation lors des redémarrages réels du plugin et du daemon, y compris les références devenues obsolètes et les erreurs de persistance.

### Élevé — sources et build obsolètes

`lib/rbd-docker.go:21-22` contient des déclarations invalides pour `VOLUME_SIZE` et `VOLUME_ORDER` : le code source amont ne peut pas compiler tel quel. `Dockerfile` utilise Ubuntu 20.04, Ceph Pacific et Go 1.16 ; `go.mod` utilise go-ceph 0.26.0, dont la matrice ne couvre pas Squid, Tentacle ou Umbrella. Au 1 décembre 2026 les versions maintenues publiées par Ceph sont Umbrella 21.2.0, Tentacle 20.2.5 et Squid 19.2.7 ; fin de support estimée de Squid le 2 décembre. go-ceph 0.42.x annonce le support des trois familles. Cibler d'abord Tentacle en production et prévoir Umbrella pour après la mise à niveau matérielle. Aligner bibliothèques de build et d'exécution, tags de compilation go-ceph, architectures et tests.

### Élevé — création, suppression et erreurs

`lib/rbd-driver-public.go:165` passe toute la chaîne d'options mkfs comme un seul argument, y compris le défaut `-O mmp` ; la vérification du type de système de fichiers et des options doit être explicite. `Create` refuse une image existante, ce qui doit être étudié face aux répétitions d'appels et à la création concurrente par plusieurs hôtes. `Remove` supprime réellement l'image RBD : documenter ce comportement et tester ses garde-fous et la protection des images utilisées. Les erreurs de certaines opérations perdent leur détail (notamment `lib/rbd-docker.go:53` et `lib/rbd-driver-public.go:211`).

### Moyen — namespace et exploitation

`lib/rbd-driver-private.go:15` inclut le namespace lors du map mais `getTheDevice` à `:100` ne l'inclut pas ; le status à `:68` ne le transmet pas non plus. Vérifier les chemins de périphériques réellement fournis par udev et utiliser une identification fiable. Les scripts Makefile utilisent un nom de conteneur temporaire partagé et des suppressions forcées de plugins (`Makefile:21`, `:30-32`) : ils ne conviennent pas à une machine de production partagée. Réduire les privilèges et l'exposition des fichiers de configuration après étude des besoins réels de krbd ; ne pas supposer que l'accès aux clés et au contrôle des périphériques est sans risque.

## Plan de validation avant production

1. Construire de manière reproductible et tester les architectures de tous les nœuds, avec Ceph Umbrella et Tentacle ; tester Squid seulement si encore requis. Tester les mêmes bibliothèques dans l'image finale.
2. Tests unitaires avec commandes simulées : options, erreurs, délais, arrêt des processus, nettoyage limité à la bonne ressource, namespaces, multiples IDs et redémarrage.
3. Cluster de test et images jetables : création, remount, multi-consommateurs, démontage, redémarrage plugin/Docker, erreurs d'authentification, OSD/mon indisponibles et privilèges blocklist insuffisants.
4. Tester crash brutal, partition client/monitors et client/OSD, puis retour de l'ancien hôte ; confirmer par les journaux Ceph et l'état des clients que l'ancien ne peut pas écrire après la reprise. Vérifier l'intégrité de données et la reprise applicative, y compris MMP et ext4. Tester aussi absence d'`exclusive-lock`, deux montages simultanés et images existantes.
5. Déployer progressivement après sauvegardes testées, en gardant le nom de driver et les options requis par les stacks, avec procédure de rollback. Ne pas remplacer le plugin actif pendant cet audit.

## Sources

- [Ceph : verrous exclusifs et blocklist](https://docs.ceph.com/en/umbrella/rbd/rbd-exclusive-locks/)
- [Ceph : versions maintenues](https://docs.ceph.com/en/latest/releases/)
- [go-ceph : matrice des versions et tags de build](https://github.com/ceph/go-ceph#supported-ceph-versions)
- [Docker : protocole des plugins volumes et IDs](https://docs.docker.com/engine/extend/plugins_volume/)
