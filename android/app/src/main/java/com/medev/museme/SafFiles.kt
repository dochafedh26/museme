package com.medev.museme

import android.content.Context
import android.net.Uri
import android.provider.DocumentsContract
import android.webkit.MimeTypeMap
import java.io.ByteArrayOutputStream

/**
 * Shared-folder access scoped to the single SAF tree the user picked
 * (ACTION_OPEN_DOCUMENT_TREE + persistable grant). Paths from the
 * client are relative segment lists (see Paths.segments); traversal
 * outside the tree is impossible by construction because every lookup
 * walks child documents by display name from the tree root.
 * Uses framework DocumentsContract directly — no androidx dependency.
 */
class SafFiles(private val ctx: Context) {

    class SafException(message: String) : Exception(message)

    data class Entry(
        val name: String,
        val dir: Boolean,
        val size: Long,
        val mtimeMs: Long,
    )

    private val resolver get() = ctx.contentResolver

    /** Tree root document URI, or null when no folder was chosen / grant lost. */
    fun rootDocumentUri(): Uri? {
        val treeUriString = Prefs.safTreeUri(ctx) ?: return null
        val treeUri = Uri.parse(treeUriString)
        val granted = resolver.persistedUriPermissions.any {
            it.uri == treeUri && it.isReadPermission
        }
        if (!granted) return null
        return try {
            DocumentsContract.buildDocumentUriUsingTree(
                treeUri, DocumentsContract.getTreeDocumentId(treeUri),
            )
        } catch (e: Exception) {
            null
        }
    }

    fun rootName(): String? {
        val root = rootDocumentUri() ?: return null
        return queryName(root) ?: Prefs.safTreeName(ctx)
    }

    private fun queryName(docUri: Uri): String? {
        resolver.query(
            docUri,
            arrayOf(DocumentsContract.Document.COLUMN_DISPLAY_NAME),
            null, null, null,
        )?.use { cursor ->
            if (cursor.moveToFirst()) return cursor.getString(0)
        }
        return null
    }

    private data class Child(
        val documentId: String,
        val name: String,
        val mimeType: String?,
        val size: Long,
        val mtimeMs: Long,
    ) {
        val dir: Boolean get() = mimeType == DocumentsContract.Document.MIME_TYPE_DIR
    }

    private fun children(treeUri: Uri, parentDocumentId: String): List<Child> {
        val childrenUri = DocumentsContract.buildChildDocumentsUriUsingTree(
            treeUri, parentDocumentId,
        )
        val projection = arrayOf(
            DocumentsContract.Document.COLUMN_DOCUMENT_ID,
            DocumentsContract.Document.COLUMN_DISPLAY_NAME,
            DocumentsContract.Document.COLUMN_MIME_TYPE,
            DocumentsContract.Document.COLUMN_SIZE,
            DocumentsContract.Document.COLUMN_LAST_MODIFIED,
        )
        val out = mutableListOf<Child>()
        resolver.query(childrenUri, projection, null, null, null)?.use { cursor ->
            while (cursor.moveToNext()) {
                out.add(
                    Child(
                        documentId = cursor.getString(0) ?: continue,
                        name = cursor.getString(1) ?: continue,
                        mimeType = cursor.getString(2),
                        size = if (cursor.isNull(3)) 0L else cursor.getLong(3),
                        mtimeMs = if (cursor.isNull(4)) 0L else cursor.getLong(4),
                    ),
                )
            }
        } ?: throw SafException("cannot read shared folder")
        return out
    }

    private fun treeUriOrThrow(): Uri {
        rootDocumentUri()
            ?: throw SafException("no shared folder chosen in the MuseME app")
        return Uri.parse(Prefs.safTreeUri(ctx))
    }

    /**
     * Walk [segments] from the tree root. Returns the document URI of the
     * final segment (root itself when empty). With [createDirs], missing
     * intermediate directories are created (write path only; the final
     * segment is never created here).
     */
    private fun resolve(
        segments: List<String>,
        createDirs: Boolean,
    ): Pair<Uri, Child?> {
        val treeUri = treeUriOrThrow()
        var parentId = DocumentsContract.getTreeDocumentId(treeUri)
        var current: Child? = null
        for ((index, segment) in segments.withIndex()) {
            val isLast = index == segments.size - 1
            val match = children(treeUri, parentId)
                .firstOrNull { it.name == segment }
            if (match == null) {
                if (!isLast && createDirs) {
                    val parentUri = DocumentsContract.buildDocumentUriUsingTree(treeUri, parentId)
                    val created = DocumentsContract.createDocument(
                        resolver, parentUri,
                        DocumentsContract.Document.MIME_TYPE_DIR, segment,
                    ) ?: throw SafException("cannot create folder: $segment")
                    parentId = DocumentsContract.getDocumentId(created)
                    current = Child(
                        parentId, segment,
                        DocumentsContract.Document.MIME_TYPE_DIR, 0L,
                        System.currentTimeMillis(),
                    )
                    continue
                }
                throw SafException("not found: ${segments.joinToString("/")}")
            }
            if (!isLast && !match.dir) {
                throw SafException("not a folder: $segment")
            }
            current = match
            parentId = match.documentId
        }
        val docUri = DocumentsContract.buildDocumentUriUsingTree(treeUri, parentId)
        return docUri to current
    }

    fun list(segments: List<String>): List<Entry> {
        val treeUri = treeUriOrThrow()
        val (docUri, child) = resolve(segments, createDirs = false)
        if (segments.isNotEmpty() && child?.dir != true) {
            throw SafException("not a folder: ${segments.joinToString("/")}")
        }
        val documentId = DocumentsContract.getDocumentId(docUri)
        return children(treeUri, documentId)
            .sortedBy { it.name.lowercase() }
            .map { Entry(it.name, it.dir, it.size, it.mtimeMs) }
    }

    /** Read up to [maxBytes]+1 bytes so the caller can flag truncation. */
    fun read(segments: List<String>, maxBytes: Int): ByteArray {
        if (segments.isEmpty()) throw SafException("path must name a file")
        val (docUri, child) = resolve(segments, createDirs = false)
        if (child?.dir == true) {
            throw SafException("is a folder: ${segments.joinToString("/")}")
        }
        val input = resolver.openInputStream(docUri)
            ?: throw SafException("cannot open file: ${segments.joinToString("/")}")
        input.use {
            val out = ByteArrayOutputStream()
            val buffer = ByteArray(64 * 1024)
            while (out.size() <= maxBytes) {
                val want = minOf(buffer.size, maxBytes + 1 - out.size())
                if (want <= 0) break
                val read = it.read(buffer, 0, want)
                if (read < 0) break
                out.write(buffer, 0, read)
            }
            return out.toByteArray()
        }
    }

    /** Create or truncate-write [data] at [segments]. */
    fun write(segments: List<String>, data: ByteArray, createDirs: Boolean) {
        if (segments.isEmpty()) throw SafException("path must name a file")
        val parentSegments = segments.dropLast(1)
        val fileName = segments.last()
        val treeUri = treeUriOrThrow()
        val (parentUri, parentChild) = resolve(parentSegments, createDirs)
        if (parentSegments.isNotEmpty() && parentChild?.dir != true) {
            throw SafException("not a folder: ${parentSegments.joinToString("/")}")
        }
        val parentId = DocumentsContract.getDocumentId(parentUri)
        val existing = children(treeUri, parentId).firstOrNull { it.name == fileName }
        val docUri: Uri = if (existing != null) {
            if (existing.dir) {
                throw SafException("is a folder: ${segments.joinToString("/")}")
            }
            DocumentsContract.buildDocumentUriUsingTree(treeUri, existing.documentId)
        } else {
            val extension = fileName.substringAfterLast('.', "").lowercase()
            val mime = MimeTypeMap.getSingleton().getMimeTypeFromExtension(extension)
                ?: "application/octet-stream"
            val created = DocumentsContract.createDocument(resolver, parentUri, mime, fileName)
                ?: throw SafException("cannot create file: $fileName")
            // Some providers append an extension derived from the MIME
            // type; rename back to the exact requested name when needed.
            val createdName = queryName(created)
            if (createdName != null && createdName != fileName) {
                try {
                    DocumentsContract.renameDocument(resolver, created, fileName)
                        ?: created
                } catch (e: Exception) {
                    created
                }
            } else {
                created
            }
        }
        // "wt" truncates before writing.
        val output = resolver.openOutputStream(docUri, "wt")
            ?: throw SafException("cannot open file for writing: $fileName")
        output.use { it.write(data) }
    }
}
