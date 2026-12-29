"use strict";

// Ported from Morning's scripts/eslint/localization.cjs (no-error-message-classification).
// Flags classifying errors by matching substrings/regexes or comparing error.message / errorMessage(err).

const STRING_CHECKS = new Set([
  "includes",
  "startsWith",
  "endsWith",
  "match",
  "matchAll",
  "search",
  "indexOf",
  "lastIndexOf",
  "localeCompare",
]);

const STRING_TRANSFORMS = new Set(["toLowerCase", "toUpperCase", "trim", "trimStart", "trimEnd", "normalize"]);
const COMPARISONS = new Set(["==", "!=", "===", "!==", "<", "<=", ">", ">="]);
const ERROR_NAME_PATTERN = /^(?:error|err|problem|reason|failure|exception)$/i;

function literal(node) {
  if (node?.type === "Literal") return node.value;
  if (node?.type === "TemplateLiteral" && !node.expressions.length) return node.quasis[0].value.cooked;
  return undefined;
}

function propName(node) {
  const property = node.property ?? node.key;
  if (!property) return undefined;
  return !node.computed && property.type === "Identifier" ? property.name : literal(property);
}

function getScopeFor(context, node) {
  if (context.sourceCode && typeof context.sourceCode.getScope === "function") {
    return context.sourceCode.getScope(node);
  }
  return context.getScope();
}

function findBinding(context, node) {
  if (node?.type !== "Identifier") return undefined;
  for (let scope = getScopeFor(context, node); scope; scope = scope.upper) {
    const variable = scope.set.get(node.name);
    if (variable && variable.isValueVariable !== false) return variable;
  }
  return undefined;
}

function typeAnnotationMentionsError(typeNode) {
  if (!typeNode) return false;
  switch (typeNode.type) {
    case "TSTypeAnnotation":
      return typeAnnotationMentionsError(typeNode.typeAnnotation);
    case "TSTypeReference":
      if (typeNode.typeName?.type === "Identifier" && /Error$/i.test(typeNode.typeName.name)) return true;
      return Boolean(typeNode.typeArguments?.params?.some(typeAnnotationMentionsError));
    case "TSUnionType":
    case "TSIntersectionType":
      return typeNode.types.some(typeAnnotationMentionsError);
    default:
      return false;
  }
}

function isRegExpCallee(node) {
  if (!node) return false;
  if (node.type === "Literal" && Boolean(node.regex)) return true;
  if (node.type === "NewExpression" && node.callee?.type === "Identifier" && node.callee.name === "RegExp") return true;
  if (node.type === "CallExpression" && node.callee?.type === "Identifier" && node.callee.name === "RegExp") return true;
  return false;
}

module.exports = {
  meta: {
    type: "problem",
    docs: {
      description: "Disallow classifying errors via regex, substring, or comparison checks on error.message.",
    },
    schema: [],
    messages: {
      code: "Do not classify an error by its message. Use a stable error code, status, or error type instead.",
    },
  },
  create(context) {
    function errorLike(node, seen = new Set()) {
      if (!node || seen.has(node)) return false;
      seen.add(node);

      if (
        node.type === "TSAsExpression" ||
        node.type === "TSTypeAssertion" ||
        node.type === "TSNonNullExpression" ||
        node.type === "TSSatisfiesExpression"
      ) {
        if (typeAnnotationMentionsError(node.typeAnnotation)) return true;
        return errorLike(node.expression, seen);
      }

      if (node.type === "MemberExpression") {
        return ERROR_NAME_PATTERN.test(propName(node) ?? "");
      }

      if (node.type === "Identifier") {
        if (ERROR_NAME_PATTERN.test(node.name)) return true;
        const variable = findBinding(context, node);
        const def = variable?.defs?.[0];
        if (!def) return false;
        if (def.type === "CatchClause") return true;
        if (typeAnnotationMentionsError(def.name?.typeAnnotation)) return true;
        if (def.type === "Variable" && def.node?.init) {
          return errorLike(def.node.init, seen);
        }
      }

      return false;
    }

    function classifiedBinding(identifier, seen) {
      const variable = findBinding(context, identifier);
      if (!variable) return false;
      return variable.references.some((ref) => ref.isRead() && isClassification(ref.identifier, seen));
    }

    function isClassification(node, seen = new Set()) {
      if (!node || seen.has(node)) return false;
      seen.add(node);

      const parent = node.parent;
      if (!parent) return false;

      switch (parent.type) {
        case "SwitchStatement":
          return parent.discriminant === node;
        case "UnaryExpression":
          if (parent.operator === "typeof") return false;
          return isClassification(parent, seen);
        case "BinaryExpression":
          return COMPARISONS.has(parent.operator) || isClassification(parent, seen);
        case "ConditionalExpression":
          if (parent.test === node) return false;
          return isClassification(parent, seen);
        case "LogicalExpression":
        case "ChainExpression":
        case "TSAsExpression":
        case "TSNonNullExpression":
        case "TSSatisfiesExpression":
        case "TSTypeAssertion":
        case "TemplateLiteral":
          return isClassification(parent, seen);
        case "MemberExpression": {
          if (parent.object !== node) return false;
          const call = parent.parent;
          if (call?.type === "CallExpression" && call.callee === parent) {
            const method = propName(parent);
            if (STRING_CHECKS.has(method)) return true;
            if (STRING_TRANSFORMS.has(method)) return isClassification(call, seen);
            return isClassification(call, seen);
          }
          return isClassification(parent, seen);
        }
        case "CallExpression": {
          const callee = parent.callee;
          if (
            callee?.type === "MemberExpression" &&
            ["test", "exec"].includes(propName(callee)) &&
            parent.arguments.includes(node)
          ) {
            if (isRegExpCallee(callee.object)) return true;
            if (callee.object?.type === "Identifier") {
              const def = findBinding(context, callee.object)?.defs?.[0];
              if (def?.type === "Variable" && isRegExpCallee(def.node?.init)) return true;
            }
          }
          return false;
        }
        case "VariableDeclarator":
          return parent.id.type === "Identifier" && parent.init === node && classifiedBinding(parent.id, seen);
        default:
          return false;
      }
    }

    function report(node) {
      context.report({ node, messageId: "code" });
    }

    return {
      MemberExpression(node) {
        if (propName(node) === "message" && errorLike(node.object) && isClassification(node)) {
          report(node);
        }
      },
      "VariableDeclarator[id.type='ObjectPattern']"(node) {
        if (!node.init || !errorLike(node.init)) return;
        for (const property of node.id.properties) {
          if (
            property.type === "Property" &&
            propName(property) === "message" &&
            property.value.type === "Identifier" &&
            classifiedBinding(property.value, new Set())
          ) {
            report(property);
          }
        }
      },
      CallExpression(node) {
        const calleeName =
          node.callee?.type === "Identifier"
            ? node.callee.name
            : node.callee?.type === "MemberExpression"
              ? propName(node.callee)
              : undefined;
        if (calleeName === "errorMessage" && isClassification(node)) {
          report(node);
        }
      },
    };
  },
};
