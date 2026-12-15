/**
 * @name Modeled cryptographic operation
 * @description Inventory modeled cryptographic operations for post-quantum migration assessment.
 * @kind problem
 * @problem.severity recommendation
 * @precision medium
 * @id go/crypto-inventory
 */

import go

from Cryptography::CryptographicOperation operation, Cryptography::CryptographicAlgorithm algorithm
where algorithm = operation.getAlgorithm()
select operation, "Modeled cryptographic algorithm: " + algorithm.getName() + "."
